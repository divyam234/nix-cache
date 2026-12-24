package pack

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"nixcache/internal/cacheindex"
)

type AssetReport struct {
	Name        string
	ReleaseTag  string
	Size        int64
	LiveBytes   int64
	LiveRatio   float64
	Paths       int
	Compression string
}

type IndexReport struct {
	Version          int
	GeneratedAt      string
	TotalPaths       int
	RawPaths         int
	ZstdPaths        int
	TotalNarBytes    int64
	TotalStoredBytes int64
	TotalAssetBytes  int64
	Assets           []AssetReport
}

type ChunkVerifyReport struct {
	ChunkName     string
	VerifiedPaths int
	SkippedPaths  int
	RawBytes      int64
	StoredBytes   int64
}

func InspectIndex(indexPath string) (*IndexReport, error) {
	data, err := os.ReadFile(indexPath)
	if err != nil {
		return nil, fmt.Errorf("read index: %w", err)
	}
	doc, err := cacheindex.Parse(data, "")
	if err != nil {
		return nil, fmt.Errorf("parse index: %w", err)
	}
	report := &IndexReport{
		Version:     doc.Version,
		GeneratedAt: doc.GeneratedAt,
		TotalPaths:  len(doc.Paths),
	}

	assetLive := make(map[string]int64, len(doc.Assets))
	assetPathSet := make(map[string]map[string]bool, len(doc.Assets))
	assetComp := make(map[string]map[string]bool, len(doc.Assets))

	for storeHash, entry := range doc.Paths {
		fields := cacheindex.ParseNarInfo(entry.NarInfo)
		comp := fields["Compression"]
		switch comp {
		case "zstd":
			report.ZstdPaths++
		case "none":
			report.RawPaths++
		}
		if narSize, err := strconv.ParseInt(fields["NarSize"], 10, 64); err == nil {
			report.TotalNarBytes += narSize
		}
		report.TotalStoredBytes += entry.NAR.Size
		for _, extent := range entry.NAR.Extents {
			assetLive[extent.Asset] += extent.Length
			if assetPathSet[extent.Asset] == nil {
				assetPathSet[extent.Asset] = make(map[string]bool)
			}
			assetPathSet[extent.Asset][storeHash] = true
			if assetComp[extent.Asset] == nil {
				assetComp[extent.Asset] = make(map[string]bool)
			}
			assetComp[extent.Asset][comp] = true
		}
	}

	assetNames := make([]string, 0, len(doc.Assets))
	for name := range doc.Assets {
		assetNames = append(assetNames, name)
	}
	sort.Strings(assetNames)

	for _, name := range assetNames {
		asset := doc.Assets[name]
		report.TotalAssetBytes += asset.Size
		live := assetLive[name]
		ratio := 0.0
		if asset.Size > 0 {
			ratio = float64(live) / float64(asset.Size)
		}
		compLabel := "empty"
		if comps := assetComp[name]; len(comps) == 1 {
			for k := range comps {
				compLabel = k
			}
		} else if len(comps) > 1 {
			compLabel = "mixed"
		}
		report.Assets = append(report.Assets, AssetReport{
			Name:        name,
			ReleaseTag:  releaseTagFromURL(asset.URL),
			Size:        asset.Size,
			LiveBytes:   live,
			LiveRatio:   ratio,
			Paths:       len(assetPathSet[name]),
			Compression: compLabel,
		})
	}
	return report, nil
}

func FormatIndexReport(r *IndexReport) string {
	var b strings.Builder
	ratio := 100.0
	if r.TotalNarBytes > 0 {
		ratio = 100.0 * float64(r.TotalStoredBytes) / float64(r.TotalNarBytes)
	}
	fmt.Fprintf(&b, "Index v%d  generated_at=%s\n", r.Version, r.GeneratedAt)
	fmt.Fprintf(&b, "Paths: %d total (zstd=%d, none=%d)\n", r.TotalPaths, r.ZstdPaths, r.RawPaths)
	fmt.Fprintf(&b, "Size:  nar=%s  stored=%s (%.1f%% of raw)  assets=%s (%d chunks)\n",
		formatBytes(r.TotalNarBytes),
		formatBytes(r.TotalStoredBytes),
		ratio,
		formatBytes(r.TotalAssetBytes),
		len(r.Assets),
	)
	if len(r.Assets) > 0 {
		fmt.Fprintf(&b, "\n%-44s %-20s %10s %10s %7s %6s %6s\n",
			"ASSET", "RELEASE", "SIZE", "LIVE", "RATIO", "PATHS", "COMP")
		for _, a := range r.Assets {
			fmt.Fprintf(&b, "%-44s %-20s %10s %10s %6.1f%% %6d %6s\n",
				a.Name, a.ReleaseTag, formatBytes(a.Size), formatBytes(a.LiveBytes),
				a.LiveRatio*100, a.Paths, a.Compression)
		}
	}
	return b.String()
}

func VerifyChunk(indexPath, chunkPath string) (*ChunkVerifyReport, error) {
	data, err := os.ReadFile(indexPath)
	if err != nil {
		return nil, fmt.Errorf("read index: %w", err)
	}
	doc, err := cacheindex.Parse(data, "")
	if err != nil {
		return nil, fmt.Errorf("parse index: %w", err)
	}
	chunkName := filepath.Base(chunkPath)
	asset, ok := doc.Assets[chunkName]
	if !ok {
		return nil, fmt.Errorf("asset %q not found in index", chunkName)
	}
	info, err := os.Stat(chunkPath)
	if err != nil {
		return nil, fmt.Errorf("stat chunk: %w", err)
	}
	if info.Size() != asset.Size {
		return nil, fmt.Errorf("chunk %s size mismatch: disk=%d index=%d", chunkName, info.Size(), asset.Size)
	}
	chunkFile, err := os.Open(chunkPath)
	if err != nil {
		return nil, fmt.Errorf("open chunk: %w", err)
	}
	defer chunkFile.Close()

	report := &ChunkVerifyReport{ChunkName: chunkName}
	hashes := make([]string, 0, len(doc.Paths))
	for storeHash := range doc.Paths {
		hashes = append(hashes, storeHash)
	}
	sort.Strings(hashes)

	for _, storeHash := range hashes {
		entry := doc.Paths[storeHash]
		touchesChunk := false
		allInChunk := true
		for _, ext := range entry.NAR.Extents {
			if ext.Asset == chunkName {
				touchesChunk = true
			} else {
				allInChunk = false
			}
		}
		if !touchesChunk {
			continue
		}
		if !allInChunk {
			report.SkippedPaths++
			continue
		}
		if err := verifyEntryInChunk(chunkFile, storeHash, entry, report); err != nil {
			return report, err
		}
	}
	return report, nil
}

func verifyEntryInChunk(chunkFile *os.File, storeHash string, entry cacheindex.PathEntry, report *ChunkVerifyReport) error {
	fields := cacheindex.ParseNarInfo(entry.NarInfo)
	comp := fields["Compression"]
	expectedFileHash := fields["FileHash"]
	expectedNarHash := fields["NarHash"]
	expectedNarSize, err := strconv.ParseInt(fields["NarSize"], 10, 64)
	if err != nil {
		return fmt.Errorf("%s: invalid NarSize: %w", storeHash, err)
	}

	readers := make([]io.Reader, 0, len(entry.NAR.Extents))
	for _, ext := range entry.NAR.Extents {
		readers = append(readers, io.NewSectionReader(chunkFile, ext.Offset, ext.Length))
	}
	joined := io.MultiReader(readers...)
	fileHasher := sha256.New()
	counted := io.TeeReader(joined, fileHasher)

	var narSize int64
	var actualNarHash string
	if comp == "zstd" {
		cmd := exec.Command("zstd", "-d", "-q", "-c")
		cmd.Stdin = counted
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return fmt.Errorf("%s: zstd pipe: %w", storeHash, err)
		}
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("%s: start zstd: %w", storeHash, err)
		}
		narHasher := sha256.New()
		n, copyErr := io.Copy(narHasher, stdout)
		waitErr := cmd.Wait()
		if copyErr != nil {
			return fmt.Errorf("%s: decompress zstd: %w", storeHash, copyErr)
		}
		if waitErr != nil {
			return fmt.Errorf("%s: zstd failed: %w: %s", storeHash, waitErr, strings.TrimSpace(stderr.String()))
		}
		narSize = n
		actualNarHash = formatSHA256SRI(narHasher.Sum(nil))
	} else {
		n, err := io.Copy(io.Discard, counted)
		if err != nil {
			return fmt.Errorf("%s: read raw NAR: %w", storeHash, err)
		}
		narSize = n
		actualNarHash = formatSHA256SRI(fileHasher.Sum(nil))
	}

	actualFileHash := formatSHA256SRI(fileHasher.Sum(nil))
	if expectedFileHash != "" && actualFileHash != expectedFileHash {
		return fmt.Errorf("%s: FileHash mismatch: got %s, want %s", storeHash, actualFileHash, expectedFileHash)
	}
	if narSize != expectedNarSize {
		return fmt.Errorf("%s: NarSize mismatch: got %d, want %d", storeHash, narSize, expectedNarSize)
	}
	if expectedNarHash != "" && actualNarHash != expectedNarHash {
		return fmt.Errorf("%s: NarHash mismatch: got %s, want %s", storeHash, actualNarHash, expectedNarHash)
	}
	report.VerifiedPaths++
	report.StoredBytes += entry.NAR.Size
	report.RawBytes += narSize
	return nil
}

func formatSHA256SRI(sum []byte) string {
	return "sha256-" + base64.StdEncoding.EncodeToString(sum)
}

func releaseTagFromURL(url string) string {
	_, rest, ok := strings.Cut(url, "/releases/download/")
	if !ok {
		return "-"
	}
	tag, _, _ := strings.Cut(rest, "/")
	if tag == "" {
		return "-"
	}
	return tag
}

func formatBytes(n int64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case n >= gib:
		return fmt.Sprintf("%.2f GiB", float64(n)/float64(gib))
	case n >= mib:
		return fmt.Sprintf("%.2f MiB", float64(n)/float64(mib))
	case n >= kib:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(kib))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
