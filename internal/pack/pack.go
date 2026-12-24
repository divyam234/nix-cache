package pack

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"nixcache/internal/cacheindex"
)

type Options struct {
	CacheDir      string
	OutputDir     string
	AssetBaseURL  string
	Prefix        string
	PublicKey     string
	PreviousIndex string
	DropFile      string
	IndexName     string
	ChunkSize     int64
}

type ExportOptions struct {
	PathsFile      string
	ClosureFile    string
	OutputDir      string
	AssetBaseURL   string
	Prefix         string
	CompactPrefix  string
	PublicKey      string
	SigningKey     string
	PreviousIndex  string
	IndexName      string
	Compression    string
	ZstdLevel      int
	Workers        int
	Recompress     bool
	ProxyURL       string
	ChunkSize      int64
	MinLiveRatio   float64
	SmallChunkSize int64
	MaxSmallChunks int
}

type ExportStats struct {
	Added           int
	Reused          int
	Compacted       int
	Recompressed    int
	CompactedChunks int
}

type MergeOptions struct {
	PublicKey   string
	Output      string
	Inputs      []string
	PreferChunk string
}

type GCPlanOptions struct {
	IndexPath      string
	PrevIndexPath  string
	AssetsJSONPath string
	Prefix         string
}

type preparedNAR struct {
	storeHash string
	narInfo   string
	fileHash  string
	fileSize  int64
	tempPath  string
}

type storeBackend struct {
	hasLocal    func(path string) bool
	sign        func(paths []string, signingKey string) error
	query       func(paths []string) (map[string]pathInfo, error)
	stream      func(path string, expectedSize int64, writer *chunkWriter) ([]cacheindex.Extent, error)
	prepareZstd func(path, storeHash string, info pathInfo, level int, tempDir string) (preparedNAR, error)
	httpClient  *http.Client
}

var defaultStoreBackend = storeBackend{
	hasLocal: func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	},
	sign:        signPaths,
	query:       queryPathInfo,
	stream:      streamNixNAR,
	prepareZstd: prepareLocalZstdNAR,
	httpClient:  &http.Client{Timeout: 10 * time.Minute},
}

type pathInfo struct {
	Deriver    *string  `json:"deriver"`
	NarHash    string   `json:"narHash"`
	NarSize    int64    `json:"narSize"`
	References []string `json:"references"`
	Signatures []string `json:"signatures"`
}

type chunkWriter struct {
	outputDir    string
	prefix       string
	assetBaseURL string
	chunkSize    int64
	assets       map[string]cacheindex.Asset
	number       int
	file         *os.File
	name         string
	size         int64
}

func Run(options Options) (int, int, error) {
	if options.ChunkSize <= 0 {
		return 0, 0, errors.New("chunk size must be positive")
	}
	if options.IndexName == "" {
		options.IndexName = "index.json"
	}
	if err := os.MkdirAll(options.OutputDir, 0o755); err != nil {
		return 0, 0, fmt.Errorf("create output directory: %w", err)
	}
	document, err := loadIndex(options.PreviousIndex, options.PublicKey)
	if err != nil {
		return 0, 0, err
	}
	document.GeneratedAt = time.Now().UTC().Format(time.RFC3339)
	dropped, err := readDropFile(options.DropFile)
	if err != nil {
		return 0, 0, err
	}

	files, err := filepath.Glob(filepath.Join(options.CacheDir, "*.narinfo"))
	if err != nil {
		return 0, 0, fmt.Errorf("list narinfos: %w", err)
	}
	sort.Strings(files)
	writer := &chunkWriter{
		outputDir:    options.OutputDir,
		prefix:       options.Prefix,
		assetBaseURL: strings.TrimRight(options.AssetBaseURL, "/"),
		chunkSize:    options.ChunkSize,
		assets:       document.Assets,
	}
	added, skipped := 0, 0
	for _, narInfoPath := range files {
		storeHash := strings.TrimSuffix(filepath.Base(narInfoPath), ".narinfo")
		if !cacheindex.ValidStoreHash(storeHash) {
			return added, skipped, fmt.Errorf("invalid narinfo filename %q", filepath.Base(narInfoPath))
		}
		if _, exists := document.Paths[storeHash]; exists || dropped[storeHash] {
			skipped++
			continue
		}
		textBytes, err := os.ReadFile(narInfoPath)
		if err != nil {
			return added, skipped, fmt.Errorf("read %s: %w", narInfoPath, err)
		}
		text := string(textBytes)
		fields := parseNarInfo(text)
		if fields["Compression"] != "none" {
			return added, skipped, fmt.Errorf("%s: Compression must be none", filepath.Base(narInfoPath))
		}
		relativeURL := fields["URL"]
		if relativeURL == "" || filepath.IsAbs(relativeURL) || strings.Contains(relativeURL, "..") {
			return added, skipped, fmt.Errorf("%s: invalid NAR URL", filepath.Base(narInfoPath))
		}
		narPath := filepath.Join(options.CacheDir, filepath.FromSlash(relativeURL))
		info, err := os.Stat(narPath)
		if err != nil {
			return added, skipped, fmt.Errorf("stat NAR for %s: %w", storeHash, err)
		}
		fileSize, err := strconv.ParseInt(fields["FileSize"], 10, 64)
		if err != nil || fileSize != info.Size() {
			return added, skipped, fmt.Errorf("%s: FileSize does not match raw NAR", filepath.Base(narInfoPath))
		}
		narSize, err := strconv.ParseInt(fields["NarSize"], 10, 64)
		if err != nil || narSize != info.Size() {
			return added, skipped, fmt.Errorf("%s: NarSize does not match raw NAR", filepath.Base(narInfoPath))
		}
		extents, err := writer.add(narPath, info.Size())
		if err != nil {
			return added, skipped, err
		}
		rewritten, err := rewriteURL(text, storeHash)
		if err != nil {
			return added, skipped, fmt.Errorf("%s: %w", filepath.Base(narInfoPath), err)
		}
		document.Paths[storeHash] = cacheindex.PathEntry{
			NarInfo: rewritten,
			NAR: cacheindex.NAR{
				Size:     info.Size(),
				FileHash: fields["FileHash"],
				Extents:  extents,
			},
		}
		added++
	}
	if err := writer.close(); err != nil {
		return added, skipped, err
	}
	if err := document.Validate(""); err != nil {
		return added, skipped, fmt.Errorf("validate generated index: %w", err)
	}
	data, err := document.Marshal()
	if err != nil {
		return added, skipped, err
	}
	if err := writeAtomic(filepath.Join(options.OutputDir, options.IndexName), data); err != nil {
		return added, skipped, err
	}
	return added, skipped, nil
}

func Export(options ExportOptions) (ExportStats, error) {
	return exportWithBackend(options, defaultStoreBackend)
}

func exportWithBackend(options ExportOptions, backend storeBackend) (ExportStats, error) {
	var stats ExportStats
	if options.ChunkSize <= 0 {
		return stats, errors.New("chunk size must be positive")
	}
	if options.MinLiveRatio < 0 || options.MinLiveRatio > 1 {
		return stats, errors.New("min-live-ratio must be between 0 and 1")
	}
	if options.SmallChunkSize < 0 || options.MaxSmallChunks < 0 {
		return stats, errors.New("compaction chunk thresholds must be non-negative")
	}
	if options.Compression == "" {
		options.Compression = "none"
	}
	if !cacheindex.SupportedCompression(options.Compression) {
		return stats, fmt.Errorf("unsupported compression %q", options.Compression)
	}
	if options.ZstdLevel <= 0 {
		options.ZstdLevel = 3
	}
	if options.Workers <= 0 {
		options.Workers = min(max(runtime.NumCPU(), 1), 8)
	}
	if options.IndexName == "" {
		options.IndexName = "index.json"
	}
	if backend.hasLocal == nil {
		backend.hasLocal = defaultStoreBackend.hasLocal
	}
	if backend.httpClient == nil {
		backend.httpClient = defaultStoreBackend.httpClient
	}
	if backend.prepareZstd == nil {
		backend.prepareZstd = defaultStoreBackend.prepareZstd
	}

	selectedPaths, err := readPathLines(options.PathsFile)
	if err != nil {
		return stats, err
	}
	if err := os.MkdirAll(options.OutputDir, 0o755); err != nil {
		return stats, fmt.Errorf("create output directory: %w", err)
	}
	prevDoc, err := loadIndex(options.PreviousIndex, options.PublicKey)
	if err != nil {
		return stats, err
	}

	var document *cacheindex.Document
	var toExport []string
	queued := make(map[string]bool)

	if options.ClosureFile == "" {
		document = prevDoc
		document.GeneratedAt = time.Now().UTC().Format(time.RFC3339)
		for _, path := range selectedPaths {
			storeHash := storeHashFromPath(path)
			if !cacheindex.ValidStoreHash(storeHash) {
				return stats, fmt.Errorf("invalid store path %q", path)
			}
			if _, exists := document.Paths[storeHash]; exists || queued[storeHash] {
				continue
			}
			toExport = append(toExport, path)
			queued[storeHash] = true
			stats.Added++
		}
	} else {
		closurePaths, err := readPathLines(options.ClosureFile)
		if err != nil {
			return stats, err
		}
		closureHashes := make(map[string]bool, len(closurePaths))
		for _, path := range closurePaths {
			storeHash := storeHashFromPath(path)
			if !cacheindex.ValidStoreHash(storeHash) {
				return stats, fmt.Errorf("invalid closure store path %q", path)
			}
			closureHashes[storeHash] = true
		}
		compactChunks := selectCompactionChunks(prevDoc, closureHashes, options)
		stats.CompactedChunks = len(compactChunks)
		document = cacheindex.Empty(options.PublicKey, time.Now().UTC().Format(time.RFC3339))

		for _, path := range closurePaths {
			storeHash := storeHashFromPath(path)
			entry, exists := prevDoc.Paths[storeHash]
			if !exists {
				continue
			}
			if usesAnyAsset(entry, compactChunks) {
				if !queued[storeHash] {
					toExport = append(toExport, path)
					queued[storeHash] = true
					if options.Recompress && cacheindex.EntryCompression(entry.NarInfo) != options.Compression {
						stats.Recompressed++
					} else {
						stats.Compacted++
					}
				}
				continue
			}
			extents := append([]cacheindex.Extent(nil), entry.NAR.Extents...)
			entry.NAR.Extents = extents
			document.Paths[storeHash] = entry
			for _, extent := range extents {
				document.Assets[extent.Asset] = prevDoc.Assets[extent.Asset]
			}
			stats.Reused++
		}
		for _, path := range selectedPaths {
			storeHash := storeHashFromPath(path)
			if !cacheindex.ValidStoreHash(storeHash) {
				return stats, fmt.Errorf("invalid store path %q", path)
			}
			if _, reused := document.Paths[storeHash]; reused || queued[storeHash] {
				continue
			}
			toExport = append(toExport, path)
			queued[storeHash] = true
			stats.Added++
		}
	}

	sort.Strings(toExport)
	if len(toExport) == 0 {
		return stats, writeDocument(filepath.Join(options.OutputDir, options.IndexName), document)
	}

	var localPaths []string
	localSet := make(map[string]bool, len(toExport))
	for _, path := range toExport {
		if backend.hasLocal(path) {
			localPaths = append(localPaths, path)
			localSet[path] = true
			continue
		}
		storeHash := storeHashFromPath(path)
		if _, inPrev := prevDoc.Paths[storeHash]; !inPrev || options.ProxyURL == "" {
			return stats, fmt.Errorf("store path %s is not present locally and cannot be fetched from proxy", path)
		}
	}

	var metadata map[string]pathInfo
	if len(localPaths) > 0 {
		if err := backend.sign(localPaths, options.SigningKey); err != nil {
			return stats, err
		}
		metadata, err = backend.query(localPaths)
		if err != nil {
			return stats, err
		}
		for _, path := range localPaths {
			info, exists := metadata[path]
			if !exists {
				return stats, fmt.Errorf("nix path-info returned no metadata for %s", path)
			}
			if info.NarSize <= 0 || info.NarHash == "" {
				return stats, fmt.Errorf("nix path-info returned invalid NAR metadata for %s", path)
			}
			if !hasSignature(info.Signatures, options.PublicKey) {
				return stats, fmt.Errorf("%s is not signed by the configured cache key", path)
			}
		}
	}

	writer := &chunkWriter{
		outputDir:    options.OutputDir,
		prefix:       options.Prefix,
		assetBaseURL: strings.TrimRight(options.AssetBaseURL, "/"),
		chunkSize:    options.ChunkSize,
		assets:       document.Assets,
	}

	if options.Compression == "none" && len(localPaths) == len(toExport) {
		for _, path := range toExport {
			storeHash := storeHashFromPath(path)
			info := metadata[path]
			extents, err := backend.stream(path, info.NarSize, writer)
			if err != nil {
				return stats, err
			}
			document.Paths[storeHash] = cacheindex.PathEntry{
				NarInfo: makeNarInfo(path, storeHash, info, "none", info.NarHash, info.NarSize),
				NAR: cacheindex.NAR{
					Size:     info.NarSize,
					FileHash: info.NarHash,
					Extents:  extents,
				},
			}
		}
	} else {
		if err := exportParallelPrepared(toExport, localSet, metadata, prevDoc, options, backend, writer, document); err != nil {
			return stats, err
		}
	}

	if err := writer.close(); err != nil {
		return stats, err
	}
	document.PruneUnusedAssets()
	return stats, writeDocument(filepath.Join(options.OutputDir, options.IndexName), document)
}

func exportParallelPrepared(
	toExport []string,
	localSet map[string]bool,
	metadata map[string]pathInfo,
	prevDoc *cacheindex.Document,
	options ExportOptions,
	backend storeBackend,
	writer *chunkWriter,
	document *cacheindex.Document,
) error {
	tempDir, err := os.MkdirTemp(options.OutputDir, ".export-tmp-*")
	if err != nil {
		return fmt.Errorf("create export temp dir: %w", err)
	}
	defer os.RemoveAll(tempDir)

	type taskResult struct {
		item preparedNAR
		err  error
	}

	workers := max(options.Workers, 1)
	sem := make(chan struct{}, workers)
	slots := make([]chan taskResult, len(toExport))
	for i := range slots {
		slots[i] = make(chan taskResult, 1)
	}

	var wg sync.WaitGroup
	stopCh := make(chan struct{})
	var stopOnce sync.Once
	cancel := func() { stopOnce.Do(func() { close(stopCh) }) }

	go func() {
		for i, path := range toExport {
			select {
			case sem <- struct{}{}:
			case <-stopCh:
				return
			}
			wg.Add(1)
			go func(idx int, p string) {
				defer wg.Done()
				storeHash := storeHashFromPath(p)
				var item preparedNAR
				var prepErr error
				if localSet[p] {
					info := metadata[p]
					if options.Compression == "zstd" {
						item, prepErr = backend.prepareZstd(p, storeHash, info, options.ZstdLevel, tempDir)
					} else {
						item, prepErr = prepareLocalRawNAR(p, storeHash, info, tempDir)
					}
				} else {
					item, prepErr = prepareRemoteNAR(storeHash, prevDoc.Paths[storeHash], options, backend.httpClient, tempDir)
				}
				slots[idx] <- taskResult{item: item, err: prepErr}
			}(i, path)
		}
	}()

	var firstErr error
	for i := range toExport {
		res := <-slots[i]
		if res.err != nil {
			if res.item.tempPath != "" {
				_ = os.Remove(res.item.tempPath)
			}
			<-sem
			if firstErr == nil {
				firstErr = res.err
				cancel()
			}
			break
		}
		extents, addErr := writer.add(res.item.tempPath, res.item.fileSize)
		_ = os.Remove(res.item.tempPath)
		<-sem
		if addErr != nil {
			firstErr = addErr
			cancel()
			break
		}
		document.Paths[res.item.storeHash] = cacheindex.PathEntry{
			NarInfo: res.item.narInfo,
			NAR: cacheindex.NAR{
				Size:     res.item.fileSize,
				FileHash: res.item.fileHash,
				Extents:  extents,
			},
		}
	}
	cancel()
	wg.Wait()
	return firstErr
}

type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func prepareLocalZstdNAR(path, storeHash string, info pathInfo, level int, tempDir string) (preparedNAR, error) {
	tmpFile, err := os.CreateTemp(tempDir, storeHash+"-*.nar.zst")
	if err != nil {
		return preparedNAR{}, fmt.Errorf("create temp zstd file for %s: %w", path, err)
	}
	tempPath := tmpFile.Name()
	cleanup := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tempPath)
	}

	packCmd := exec.Command("nix", "nar", "pack", path)
	packOut, err := packCmd.StdoutPipe()
	if err != nil {
		cleanup()
		return preparedNAR{}, fmt.Errorf("open NAR stream for %s: %w", path, err)
	}
	var packStderr bytes.Buffer
	packCmd.Stderr = &packStderr

	counter := &countReader{r: packOut}
	zstdCmd := exec.Command("zstd", "-q", fmt.Sprintf("-%d", level), "-c")
	zstdCmd.Stdin = counter
	zstdOut, err := zstdCmd.StdoutPipe()
	if err != nil {
		cleanup()
		return preparedNAR{}, fmt.Errorf("open zstd stream for %s: %w", path, err)
	}
	var zstdStderr bytes.Buffer
	zstdCmd.Stderr = &zstdStderr

	if err := packCmd.Start(); err != nil {
		cleanup()
		return preparedNAR{}, fmt.Errorf("start nix nar pack for %s: %w", path, err)
	}
	if err := zstdCmd.Start(); err != nil {
		_ = packCmd.Process.Kill()
		_ = packCmd.Wait()
		cleanup()
		return preparedNAR{}, fmt.Errorf("start zstd for %s: %w", path, err)
	}

	fileHasher := sha256.New()
	fileSize, copyErr := io.Copy(io.MultiWriter(tmpFile, fileHasher), zstdOut)
	zstdWaitErr := zstdCmd.Wait()
	packWaitErr := packCmd.Wait()
	closeErr := tmpFile.Close()

	if copyErr != nil {
		_ = os.Remove(tempPath)
		return preparedNAR{}, fmt.Errorf("compress NAR for %s: %w", path, copyErr)
	}
	if packWaitErr != nil {
		_ = os.Remove(tempPath)
		return preparedNAR{}, fmt.Errorf("export NAR for %s: %w: %s", path, packWaitErr, strings.TrimSpace(packStderr.String()))
	}
	if zstdWaitErr != nil {
		_ = os.Remove(tempPath)
		return preparedNAR{}, fmt.Errorf("zstd compress for %s: %w: %s", path, zstdWaitErr, strings.TrimSpace(zstdStderr.String()))
	}
	if closeErr != nil {
		_ = os.Remove(tempPath)
		return preparedNAR{}, fmt.Errorf("close temp zstd for %s: %w", path, closeErr)
	}
	if counter.n != info.NarSize {
		_ = os.Remove(tempPath)
		return preparedNAR{}, fmt.Errorf("NAR size mismatch for %s: got %d, want %d", path, counter.n, info.NarSize)
	}
	fileHash := formatSHA256SRI(fileHasher.Sum(nil))
	return preparedNAR{
		storeHash: storeHash,
		narInfo:   makeNarInfo(path, storeHash, info, "zstd", fileHash, fileSize),
		fileHash:  fileHash,
		fileSize:  fileSize,
		tempPath:  tempPath,
	}, nil
}

func prepareLocalRawNAR(path, storeHash string, info pathInfo, tempDir string) (preparedNAR, error) {
	tmpFile, err := os.CreateTemp(tempDir, storeHash+"-*.nar")
	if err != nil {
		return preparedNAR{}, fmt.Errorf("create temp NAR file for %s: %w", path, err)
	}
	tempPath := tmpFile.Name()
	packCmd := exec.Command("nix", "nar", "pack", path)
	packCmd.Stdout = tmpFile
	var stderr bytes.Buffer
	packCmd.Stderr = &stderr
	runErr := packCmd.Run()
	closeErr := tmpFile.Close()
	if runErr != nil {
		_ = os.Remove(tempPath)
		return preparedNAR{}, fmt.Errorf("export NAR for %s: %w: %s", path, runErr, strings.TrimSpace(stderr.String()))
	}
	if closeErr != nil {
		_ = os.Remove(tempPath)
		return preparedNAR{}, fmt.Errorf("close temp NAR for %s: %w", path, closeErr)
	}
	stat, err := os.Stat(tempPath)
	if err != nil || stat.Size() != info.NarSize {
		_ = os.Remove(tempPath)
		return preparedNAR{}, fmt.Errorf("NAR size mismatch for %s", path)
	}
	return preparedNAR{
		storeHash: storeHash,
		narInfo:   makeNarInfo(path, storeHash, info, "none", info.NarHash, info.NarSize),
		fileHash:  info.NarHash,
		fileSize:  info.NarSize,
		tempPath:  tempPath,
	}, nil
}

func prepareRemoteNAR(storeHash string, prevEntry cacheindex.PathEntry, options ExportOptions, client *http.Client, tempDir string) (preparedNAR, error) {
	fields := cacheindex.ParseNarInfo(prevEntry.NarInfo)
	prevComp := fields["Compression"]
	prevURL := strings.TrimLeft(fields["URL"], "/")
	if prevURL == "" {
		return preparedNAR{}, fmt.Errorf("previous narinfo for %s has no URL", storeHash)
	}
	endpoint := strings.TrimRight(options.ProxyURL, "/") + "/" + prevURL
	resp, err := client.Get(endpoint)
	if err != nil {
		return preparedNAR{}, fmt.Errorf("fetch %s from proxy: %w", storeHash, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return preparedNAR{}, fmt.Errorf("fetch %s from proxy: status %d", storeHash, resp.StatusCode)
	}

	tmpFile, err := os.CreateTemp(tempDir, storeHash+"-remote-*")
	if err != nil {
		return preparedNAR{}, fmt.Errorf("create temp file for %s: %w", storeHash, err)
	}
	tempPath := tmpFile.Name()

	inHasher := sha256.New()
	inCounter := &countReader{r: io.TeeReader(resp.Body, inHasher)}

	var outSize int64
	var outHash string
	var copyErr error

	switch {
	case prevComp == options.Compression:
		outSize, copyErr = io.Copy(tmpFile, inCounter)
		outHash = formatSHA256SRI(inHasher.Sum(nil))
	case prevComp == "none" && options.Compression == "zstd":
		outSize, outHash, copyErr = transcodeThroughZstd(inCounter, tmpFile, "-q", fmt.Sprintf("-%d", options.ZstdLevel), "-c")
	case prevComp == "zstd" && options.Compression == "none":
		outSize, outHash, copyErr = transcodeThroughZstd(inCounter, tmpFile, "-d", "-q", "-c")
	default:
		_ = tmpFile.Close()
		_ = os.Remove(tempPath)
		return preparedNAR{}, fmt.Errorf("unsupported transcode %s -> %s for %s", prevComp, options.Compression, storeHash)
	}

	closeErr := tmpFile.Close()
	if copyErr != nil {
		_ = os.Remove(tempPath)
		return preparedNAR{}, fmt.Errorf("proxy export %s: %w", storeHash, copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(tempPath)
		return preparedNAR{}, fmt.Errorf("close temp file for %s: %w", storeHash, closeErr)
	}
	if inCounter.n != prevEntry.NAR.Size {
		_ = os.Remove(tempPath)
		return preparedNAR{}, fmt.Errorf("proxy size mismatch for %s: got %d, want %d", storeHash, inCounter.n, prevEntry.NAR.Size)
	}
	actualInHash := formatSHA256SRI(inHasher.Sum(nil))
	if prevEntry.NAR.FileHash != "" && actualInHash != prevEntry.NAR.FileHash {
		_ = os.Remove(tempPath)
		return preparedNAR{}, fmt.Errorf("proxy FileHash mismatch for %s: got %s, want %s", storeHash, actualInHash, prevEntry.NAR.FileHash)
	}

	narInfo := prevEntry.NarInfo
	if prevComp != options.Compression {
		narInfo, err = cacheindex.RewriteNarInfoTransfer(prevEntry.NarInfo, storeHash, options.Compression, outHash, outSize)
		if err != nil {
			_ = os.Remove(tempPath)
			return preparedNAR{}, fmt.Errorf("rewrite narinfo for %s: %w", storeHash, err)
		}
	}
	return preparedNAR{
		storeHash: storeHash,
		narInfo:   narInfo,
		fileHash:  outHash,
		fileSize:  outSize,
		tempPath:  tempPath,
	}, nil
}

func transcodeThroughZstd(src io.Reader, dst io.Writer, args ...string) (int64, string, error) {
	cmd := exec.Command("zstd", args...)
	cmd.Stdin = src
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, "", fmt.Errorf("open zstd pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return 0, "", fmt.Errorf("start zstd: %w", err)
	}
	outHasher := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(dst, outHasher), stdout)
	waitErr := cmd.Wait()
	if copyErr != nil {
		return n, "", copyErr
	}
	if waitErr != nil {
		return n, "", fmt.Errorf("zstd %v: %w: %s", args, waitErr, strings.TrimSpace(stderr.String()))
	}
	return n, formatSHA256SRI(outHasher.Sum(nil)), nil
}

func selectCompactionChunks(prevDoc *cacheindex.Document, closureHashes map[string]bool, options ExportOptions) map[string]bool {
	compact := make(map[string]bool)
	if prevDoc == nil || len(prevDoc.Paths) == 0 || len(closureHashes) == 0 {
		return compact
	}
	liveBytes := make(map[string]int64)
	totalPrevBytes := make(map[string]int64)
	needsRecompress := make(map[string]bool)
	for storeHash, entry := range prevDoc.Paths {
		inClosure := closureHashes[storeHash]
		mismatchComp := options.Recompress && cacheindex.EntryCompression(entry.NarInfo) != options.Compression
		for _, extent := range entry.NAR.Extents {
			totalPrevBytes[extent.Asset] += extent.Length
			if inClosure {
				liveBytes[extent.Asset] += extent.Length
				if mismatchComp {
					needsRecompress[extent.Asset] = true
				}
			}
		}
	}
	var smallChunks []string
	for assetName, live := range liveBytes {
		asset, ok := prevDoc.Assets[assetName]
		if !ok || asset.Size <= 0 {
			continue
		}
		owned := options.CompactPrefix == "" || strings.HasPrefix(assetName, options.CompactPrefix)
		if owned {
			if needsRecompress[assetName] {
				compact[assetName] = true
				continue
			}
			if options.MinLiveRatio > 0 && float64(live)/float64(asset.Size) < options.MinLiveRatio {
				compact[assetName] = true
				continue
			}
			if options.MaxSmallChunks > 0 && options.SmallChunkSize > 0 && asset.Size < options.SmallChunkSize {
				smallChunks = append(smallChunks, assetName)
			}
			continue
		}
		// Reclaim chunks created by another shard once no paths outside this closure reference them.
		if live == totalPrevBytes[assetName] &&
			(needsRecompress[assetName] || (options.MinLiveRatio > 0 && float64(live)/float64(asset.Size) < options.MinLiveRatio)) {
			compact[assetName] = true
		}
	}
	if options.MaxSmallChunks > 0 && len(smallChunks) > options.MaxSmallChunks {
		for _, assetName := range smallChunks {
			compact[assetName] = true
		}
	}
	return compact
}

func usesAnyAsset(entry cacheindex.PathEntry, assets map[string]bool) bool {
	if len(assets) == 0 {
		return false
	}
	for _, extent := range entry.NAR.Extents {
		if assets[extent.Asset] {
			return true
		}
	}
	return false
}

func streamNixNAR(path string, expectedSize int64, writer *chunkWriter) ([]cacheindex.Extent, error) {
	command := exec.Command("nix", "nar", "pack", path)
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("open NAR stream for %s: %w", path, err)
	}
	var standardError bytes.Buffer
	command.Stderr = &standardError
	if err := command.Start(); err != nil {
		return nil, fmt.Errorf("start NAR export for %s: %w", path, err)
	}
	extents, copyErr := writer.addReader(stdout, expectedSize)
	extra, extraErr := io.Copy(io.Discard, stdout)
	waitErr := command.Wait()
	if copyErr != nil {
		return nil, fmt.Errorf("export NAR for %s: %w", path, copyErr)
	}
	if extraErr != nil || extra != 0 {
		return nil, fmt.Errorf("NAR size mismatch for %s", path)
	}
	if waitErr != nil {
		return nil, fmt.Errorf("export NAR for %s: %w: %s", path, waitErr, strings.TrimSpace(standardError.String()))
	}
	return extents, nil
}

func readPathLines(path string) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open paths file: %w", err)
	}
	defer file.Close()
	seen := make(map[string]bool)
	var paths []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		value := strings.TrimSpace(scanner.Text())
		if value != "" && !seen[value] {
			seen[value] = true
			paths = append(paths, value)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read paths file: %w", err)
	}
	sort.Strings(paths)
	return paths, nil
}

func signPaths(paths []string, signingKey string) error {
	command := exec.Command("nix", "store", "sign", "--stdin", "--key-file", signingKey)
	command.Stdin = strings.NewReader(strings.Join(paths, "\n") + "\n")
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("sign store paths: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func queryPathInfo(paths []string) (map[string]pathInfo, error) {
	command := exec.Command("nix", "path-info", "--json", "--json-format", "1", "--sigs", "--stdin")
	command.Stdin = strings.NewReader(strings.Join(paths, "\n") + "\n")
	output, err := command.Output()
	if err != nil {
		if exitError, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("query path metadata: %w: %s", err, strings.TrimSpace(string(exitError.Stderr)))
		}
		return nil, fmt.Errorf("query path metadata: %w", err)
	}
	var metadata map[string]pathInfo
	if err := json.Unmarshal(output, &metadata); err != nil {
		return nil, fmt.Errorf("decode path metadata: %w", err)
	}
	return metadata, nil
}

func hasSignature(signatures []string, publicKey string) bool {
	keyName, _, _ := strings.Cut(publicKey, ":")
	for _, signature := range signatures {
		if strings.HasPrefix(signature, keyName+":") {
			return true
		}
	}
	return false
}

func makeNarInfo(path, storeHash string, info pathInfo, compression, fileHash string, fileSize int64) string {
	references := make([]string, 0, len(info.References))
	for _, reference := range info.References {
		references = append(references, filepath.Base(reference))
	}
	lines := []string{
		"StorePath: " + path,
		"URL: " + cacheindex.ExpectedNARURL(storeHash, compression),
		"Compression: " + compression,
		"FileHash: " + fileHash,
		fmt.Sprintf("FileSize: %d", fileSize),
		"NarHash: " + info.NarHash,
		fmt.Sprintf("NarSize: %d", info.NarSize),
		"References: " + strings.Join(references, " "),
	}
	if info.Deriver != nil {
		lines = append(lines, "Deriver: "+filepath.Base(*info.Deriver))
	}
	for _, signature := range info.Signatures {
		lines = append(lines, "Sig: "+signature)
	}
	return strings.Join(lines, "\n") + "\n"
}

func storeHashFromPath(path string) string {
	base := filepath.Base(path)
	storeHash, _, _ := strings.Cut(base, "-")
	return storeHash
}

func writeDocument(path string, document *cacheindex.Document) error {
	if err := document.Validate(""); err != nil {
		return fmt.Errorf("validate generated index: %w", err)
	}
	data, err := document.Marshal()
	if err != nil {
		return err
	}
	return writeAtomic(path, data)
}

func Merge(publicKey, output string, inputs []string) error {
	return MergeWithOptions(MergeOptions{
		PublicKey: publicKey,
		Output:    output,
		Inputs:    inputs,
	})
}

func MergeWithOptions(options MergeOptions) error {
	merged := cacheindex.Empty(options.PublicKey, time.Now().UTC().Format(time.RFC3339))
	for _, input := range options.Inputs {
		data, err := os.ReadFile(input)
		if err != nil {
			return fmt.Errorf("read %s: %w", input, err)
		}
		document, err := cacheindex.Parse(data, "")
		if err != nil {
			return fmt.Errorf("parse %s: %w", input, err)
		}
		if document.PublicKey != options.PublicKey {
			return fmt.Errorf("%s: public key mismatch", input)
		}
		for name, asset := range document.Assets {
			if existing, exists := merged.Assets[name]; exists && existing != asset {
				return fmt.Errorf("conflicting asset %q", name)
			}
			merged.Assets[name] = asset
		}
		for storeHash, entry := range document.Paths {
			existing, exists := merged.Paths[storeHash]
			if !exists {
				merged.Paths[storeHash] = entry
				continue
			}
			if options.PreferChunk != "" &&
				usesPreferredChunk(entry, options.PreferChunk) &&
				!usesPreferredChunk(existing, options.PreferChunk) {
				merged.Paths[storeHash] = entry
			}
		}
	}
	merged.PruneUnusedAssets()
	if err := merged.Validate(""); err != nil {
		return fmt.Errorf("validate merged index: %w", err)
	}
	data, err := merged.Marshal()
	if err != nil {
		return err
	}
	return writeAtomic(options.Output, data)
}

func usesPreferredChunk(entry cacheindex.PathEntry, substr string) bool {
	if substr == "" || len(entry.NAR.Extents) == 0 {
		return false
	}
	for _, extent := range entry.NAR.Extents {
		if !strings.Contains(extent.Asset, substr) {
			return false
		}
	}
	return true
}

func IndexEqual(pathA, pathB string) (bool, error) {
	dataB, err := os.ReadFile(pathB)
	if err != nil {
		return false, fmt.Errorf("read %s: %w", pathB, err)
	}
	docB, err := cacheindex.Parse(dataB, "")
	if err != nil {
		return false, fmt.Errorf("parse %s: %w", pathB, err)
	}
	dataA, err := os.ReadFile(pathA)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("read %s: %w", pathA, err)
	}
	docA, err := cacheindex.Parse(dataA, "")
	if err != nil {
		return false, fmt.Errorf("parse %s: %w", pathA, err)
	}
	return docA.EqualContent(docB), nil
}

func PlanGC(options GCPlanOptions) ([]string, error) {
	if options.IndexPath == "" || options.AssetsJSONPath == "" {
		return nil, errors.New("index and assets-json are required")
	}
	if options.Prefix == "" {
		options.Prefix = "chunk-"
	}
	keep := make(map[string]bool)
	indexData, err := os.ReadFile(options.IndexPath)
	if err != nil {
		return nil, fmt.Errorf("read index: %w", err)
	}
	indexDoc, err := cacheindex.Parse(indexData, "")
	if err != nil {
		return nil, fmt.Errorf("parse index: %w", err)
	}
	recordReferencedAssets(keep, indexDoc)

	if options.PrevIndexPath != "" {
		prevData, err := os.ReadFile(options.PrevIndexPath)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("read previous index: %w", err)
			}
		} else {
			prevDoc, err := cacheindex.Parse(prevData, "")
			if err != nil {
				return nil, fmt.Errorf("parse previous index: %w", err)
			}
			recordReferencedAssets(keep, prevDoc)
		}
	}

	assetNames, err := parseReleaseAssets(options.AssetsJSONPath)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	var deletable []string
	for _, name := range assetNames {
		if seen[name] {
			continue
		}
		seen[name] = true
		if !strings.HasPrefix(name, options.Prefix) || !strings.HasSuffix(name, ".bin") {
			continue
		}
		if !keep[name] {
			deletable = append(deletable, name)
		}
	}
	sort.Strings(deletable)
	return deletable, nil
}

func recordReferencedAssets(keep map[string]bool, document *cacheindex.Document) {
	for name := range document.Assets {
		keep[name] = true
	}
	for _, entry := range document.Paths {
		for _, extent := range entry.NAR.Extents {
			keep[extent.Asset] = true
		}
	}
}

func parseReleaseAssets(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read assets json: %w", err)
	}
	type assetEntry struct {
		Name string `json:"name"`
	}
	trimmed := bytes.TrimSpace(data)
	var entries []assetEntry
	if len(trimmed) > 0 && trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &entries); err != nil {
			return nil, fmt.Errorf("decode assets json: %w", err)
		}
	} else {
		var wrapper struct {
			Assets []assetEntry `json:"assets"`
		}
		if err := json.Unmarshal(trimmed, &wrapper); err != nil {
			return nil, fmt.Errorf("decode assets json: %w", err)
		}
		entries = wrapper.Assets
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.Name != "" {
			names = append(names, entry.Name)
		}
	}
	return names, nil
}

func loadIndex(path, publicKey string) (*cacheindex.Document, error) {
	if path == "" {
		return cacheindex.Empty(publicKey, time.Now().UTC().Format(time.RFC3339)), nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cacheindex.Empty(publicKey, time.Now().UTC().Format(time.RFC3339)), nil
		}
		return nil, fmt.Errorf("read previous index: %w", err)
	}
	document, err := cacheindex.Parse(data, "")
	if err != nil {
		return nil, fmt.Errorf("parse previous index: %w", err)
	}
	if document.PublicKey != publicKey {
		return nil, errors.New("previous index public key does not match")
	}
	return document, nil
}

func parseNarInfo(text string) map[string]string {
	fields := make(map[string]string)
	for _, line := range strings.Split(text, "\n") {
		if name, value, found := strings.Cut(line, ": "); found {
			fields[name] = value
		}
	}
	return fields
}

func rewriteURL(text, storeHash string) (string, error) {
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	for index, line := range lines {
		if strings.HasPrefix(line, "URL: ") {
			lines[index] = "URL: nar/" + storeHash + ".nar"
			return strings.Join(lines, "\n") + "\n", nil
		}
	}
	return "", errors.New("narinfo has no URL field")
}

func readDropFile(path string) (map[string]bool, error) {
	dropped := make(map[string]bool)
	if path == "" {
		return dropped, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open drop file: %w", err)
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		value := strings.TrimSpace(scanner.Text())
		base := filepath.Base(value)
		storeHash, _, _ := strings.Cut(base, "-")
		if cacheindex.ValidStoreHash(storeHash) {
			dropped[storeHash] = true
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read drop file: %w", err)
	}
	return dropped, nil
}

func (writer *chunkWriter) open() error {
	writer.name = fmt.Sprintf("chunk-%s-%04d.bin", writer.prefix, writer.number)
	writer.number++
	file, err := os.OpenFile(filepath.Join(writer.outputDir, writer.name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("create chunk %s: %w", writer.name, err)
	}
	writer.file = file
	writer.size = 0
	return nil
}

func (writer *chunkWriter) close() error {
	if writer.file == nil {
		return nil
	}
	if err := writer.file.Sync(); err != nil {
		return fmt.Errorf("sync chunk %s: %w", writer.name, err)
	}
	if err := writer.file.Close(); err != nil {
		return fmt.Errorf("close chunk %s: %w", writer.name, err)
	}
	writer.assets[writer.name] = cacheindex.Asset{
		URL:  writer.assetBaseURL + "/" + writer.name,
		Size: writer.size,
	}
	writer.file = nil
	return nil
}

func (writer *chunkWriter) add(path string, size int64) ([]cacheindex.Extent, error) {
	if writer.file != nil && writer.size > 0 && size <= writer.chunkSize && writer.size+size > writer.chunkSize {
		if err := writer.close(); err != nil {
			return nil, err
		}
	}
	input, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open NAR %s: %w", path, err)
	}
	defer input.Close()
	return writer.addReader(input, size)
}

func (writer *chunkWriter) addReader(input io.Reader, size int64) ([]cacheindex.Extent, error) {
	if writer.file != nil && writer.size > 0 && size <= writer.chunkSize && writer.size+size > writer.chunkSize {
		if err := writer.close(); err != nil {
			return nil, err
		}
	}
	remaining := size
	var extents []cacheindex.Extent
	for remaining > 0 {
		if writer.file == nil {
			if err := writer.open(); err != nil {
				return nil, err
			}
		}
		length := min(remaining, writer.chunkSize-writer.size)
		offset := writer.size
		written, err := io.CopyN(writer.file, input, length)
		if err != nil {
			return nil, fmt.Errorf("copy NAR stream: %w", err)
		}
		writer.size += written
		remaining -= written
		extents = append(extents, cacheindex.Extent{Asset: writer.name, Offset: offset, Length: written})
		if writer.size == writer.chunkSize {
			if err := writer.close(); err != nil {
				return nil, err
			}
		}
	}
	return extents, nil
}

func writeAtomic(path string, data []byte) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	temporary, err := os.CreateTemp(directory, ".index-*")
	if err != nil {
		return fmt.Errorf("create temporary index: %w", err)
	}
	temporaryName := temporary.Name()
	defer os.Remove(temporaryName)
	if _, err := temporary.Write(data); err != nil {
		temporary.Close()
		return fmt.Errorf("write temporary index: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return fmt.Errorf("sync temporary index: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close temporary index: %w", err)
	}
	if err := os.Rename(temporaryName, path); err != nil {
		return fmt.Errorf("publish index: %w", err)
	}
	return nil
}
