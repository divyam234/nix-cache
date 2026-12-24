package pack

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"nixcache/internal/cacheindex"
)

const testHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestPackSplitsRawNARAndRewritesURL(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "cache")
	outputDir := filepath.Join(root, "output")
	if err := os.MkdirAll(filepath.Join(cacheDir, "nar"), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := []byte("abcdefghij")
	if err := os.WriteFile(filepath.Join(cacheDir, "nar", "source.nar"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	narInfo := "StorePath: /nix/store/" + testHash + "-fixture\n" +
		"URL: nar/source.nar\n" +
		"Compression: none\n" +
		"FileHash: sha256:fixture\n" +
		"FileSize: 10\n" +
		"NarHash: sha256:fixture\n" +
		"NarSize: 10\n" +
		"References: \n" +
		"Sig: cache:test\n"
	if err := os.WriteFile(filepath.Join(cacheDir, testHash+".narinfo"), []byte(narInfo), 0o644); err != nil {
		t.Fatal(err)
	}
	added, skipped, err := Run(Options{
		CacheDir:     cacheDir,
		OutputDir:    outputDir,
		AssetBaseURL: "https://example.test/release",
		Prefix:       "test",
		PublicKey:    "cache:test",
		ChunkSize:    4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if added != 1 || skipped != 0 {
		t.Fatalf("got added=%d skipped=%d", added, skipped)
	}
	data, err := os.ReadFile(filepath.Join(outputDir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	document, err := cacheindex.Parse(data, "")
	if err != nil {
		t.Fatal(err)
	}
	entry := document.Paths[testHash]
	if len(entry.NAR.Extents) != 3 {
		t.Fatalf("got %d extents, want 3", len(entry.NAR.Extents))
	}
	var rebuilt []byte
	for _, extent := range entry.NAR.Extents {
		chunk, err := os.ReadFile(filepath.Join(outputDir, extent.Asset))
		if err != nil {
			t.Fatal(err)
		}
		rebuilt = append(rebuilt, chunk[extent.Offset:extent.Offset+extent.Length]...)
	}
	if string(rebuilt) != string(raw) {
		t.Fatalf("rebuilt %q, want %q", rebuilt, raw)
	}
	if want := "URL: nar/" + testHash + ".nar\n"; !strings.Contains(entry.NarInfo, want) {
		t.Fatalf("rewritten narinfo does not contain %q", want)
	}
}

const (
	testHashA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testHashB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	testHashC = "cccccccccccccccccccccccccccccccc"
	testHashD = "dddddddddddddddddddddddddddddddd"
	testKey   = "cache:test"
)

func fixturePathEntry(hash, asset string, offset, size int64) cacheindex.PathEntry {
	return cacheindex.PathEntry{
		NarInfo: fmt.Sprintf(
			"StorePath: /nix/store/%s-pkg\nURL: nar/%s.nar\nCompression: none\nFileHash: sha256:%s\nFileSize: %d\nNarHash: sha256:%s\nNarSize: %d\nReferences: \nSig: %s\n",
			hash, hash, hash, size, hash, size, testKey,
		),
		NAR: cacheindex.NAR{
			Size:     size,
			FileHash: "sha256:" + hash,
			Extents:  []cacheindex.Extent{{Asset: asset, Offset: offset, Length: size}},
		},
	}
}

func writeFixtureIndex(t *testing.T, path string, doc *cacheindex.Document) {
	t.Helper()
	if err := doc.Validate(""); err != nil {
		t.Fatalf("fixture index invalid: %v", err)
	}
	data, err := doc.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func fakeBackend(payloads map[string][]byte) storeBackend {
	return storeBackend{
		sign: func(paths []string, signingKey string) error {
			return nil
		},
		query: func(paths []string) (map[string]pathInfo, error) {
			result := make(map[string]pathInfo, len(paths))
			for _, p := range paths {
				data, ok := payloads[p]
				if !ok {
					return nil, fmt.Errorf("missing fake payload for %s", p)
				}
				result[p] = pathInfo{
					NarHash:    "sha256:" + storeHashFromPath(p),
					NarSize:    int64(len(data)),
					Signatures: []string{testKey},
				}
			}
			return result, nil
		},
		stream: func(path string, expectedSize int64, writer *chunkWriter) ([]cacheindex.Extent, error) {
			data := payloads[path]
			return writer.addReader(bytes.NewReader(data), expectedSize)
		},
	}
}

func TestExportClosureScopedReuseAndDelta(t *testing.T) {
	root := t.TempDir()
	prev := cacheindex.Empty(testKey, "2026-01-01T00:00:00Z")
	prev.Assets["chunk-x86-64-1-0000.bin"] = cacheindex.Asset{URL: "https://example.test/cache-live/chunk-x86-64-1-0000.bin", Size: 100}
	prev.Paths[testHashA] = fixturePathEntry(testHashA, "chunk-x86-64-1-0000.bin", 0, 70)
	prev.Paths[testHashB] = fixturePathEntry(testHashB, "chunk-x86-64-1-0000.bin", 70, 30)
	prevPath := filepath.Join(root, "prev.json")
	writeFixtureIndex(t, prevPath, prev)

	pathA := "/nix/store/" + testHashA + "-pkg"
	pathC := "/nix/store/" + testHashC + "-pkg"
	closureFile := filepath.Join(root, "closure")
	selectedFile := filepath.Join(root, "selected")
	// Closure retains A (70% of chunk -> above 50% compaction threshold), drops B, adds C.
	if err := os.WriteFile(closureFile, []byte(pathA+"\n"+pathC+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(selectedFile, []byte(pathC+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	outDir := filepath.Join(root, "out")
	stats, err := exportWithBackend(ExportOptions{
		PathsFile:      selectedFile,
		ClosureFile:    closureFile,
		OutputDir:      outDir,
		AssetBaseURL:   "https://example.test/cache-live",
		Prefix:         "x86-64-2-1",
		CompactPrefix:  "chunk-x86-64-",
		PublicKey:      testKey,
		SigningKey:     "unused",
		PreviousIndex:  prevPath,
		ChunkSize:      1024,
		MinLiveRatio:   0.5,
		SmallChunkSize: 128,
		MaxSmallChunks: 8,
	}, fakeBackend(map[string][]byte{
		pathC: []byte("new-payload"),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if stats.Reused != 1 || stats.Added != 1 || stats.Compacted != 0 || stats.CompactedChunks != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	data, err := os.ReadFile(filepath.Join(outDir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := cacheindex.Parse(data, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := doc.Paths[testHashB]; ok {
		t.Fatal("dropped path B should not remain in closure-scoped index")
	}
	if doc.Paths[testHashA].NAR.Extents[0].Asset != "chunk-x86-64-1-0000.bin" {
		t.Fatalf("expected path A to reuse old chunk, got %+v", doc.Paths[testHashA].NAR.Extents)
	}
	if doc.Paths[testHashC].NAR.Extents[0].Asset != "chunk-x86-64-2-1-0000.bin" {
		t.Fatalf("expected path C in new delta chunk, got %+v", doc.Paths[testHashC].NAR.Extents)
	}
}

func TestExportCompactsLowLiveRatioChunk(t *testing.T) {
	root := t.TempDir()
	prev := cacheindex.Empty(testKey, "2026-01-01T00:00:00Z")
	prev.Assets["chunk-x86-64-1-0000.bin"] = cacheindex.Asset{URL: "https://example.test/cache-live/chunk-x86-64-1-0000.bin", Size: 100}
	prev.Paths[testHashA] = fixturePathEntry(testHashA, "chunk-x86-64-1-0000.bin", 0, 20)
	prev.Paths[testHashB] = fixturePathEntry(testHashB, "chunk-x86-64-1-0000.bin", 20, 80)
	prevPath := filepath.Join(root, "prev.json")
	writeFixtureIndex(t, prevPath, prev)

	pathA := "/nix/store/" + testHashA + "-pkg"
	closureFile := filepath.Join(root, "closure")
	selectedFile := filepath.Join(root, "selected")
	// Only A remains -> 20/100 = 20% < 50% -> chunk must compact.
	if err := os.WriteFile(closureFile, []byte(pathA+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(selectedFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	outDir := filepath.Join(root, "out")
	stats, err := exportWithBackend(ExportOptions{
		PathsFile:     selectedFile,
		ClosureFile:   closureFile,
		OutputDir:     outDir,
		AssetBaseURL:  "https://example.test/cache-live",
		Prefix:        "x86-64-2-1",
		CompactPrefix: "chunk-x86-64-",
		PublicKey:     testKey,
		SigningKey:    "unused",
		PreviousIndex: prevPath,
		ChunkSize:     1024,
		MinLiveRatio:  0.5,
	}, fakeBackend(map[string][]byte{
		pathA: bytes.Repeat([]byte("a"), 20),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if stats.Compacted != 1 || stats.CompactedChunks != 1 || stats.Reused != 0 || stats.Added != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	data, err := os.ReadFile(filepath.Join(outDir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := cacheindex.Parse(data, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, oldStillPresent := doc.Assets["chunk-x86-64-1-0000.bin"]; oldStillPresent {
		t.Fatal("compacted chunk should not remain in index assets")
	}
	if got := doc.Paths[testHashA].NAR.Extents[0].Asset; got != "chunk-x86-64-2-1-0000.bin" {
		t.Fatalf("expected compacted path in new chunk, got %q", got)
	}
}

func TestExportCompactsExcessSmallChunks(t *testing.T) {
	root := t.TempDir()
	prev := cacheindex.Empty(testKey, "2026-01-01T00:00:00Z")
	hashes := []string{testHashA, testHashB, testHashC}
	var closureLines []string
	payloads := make(map[string][]byte)
	for i, h := range hashes {
		asset := fmt.Sprintf("chunk-x86-64-%d-0000.bin", i+1)
		prev.Assets[asset] = cacheindex.Asset{URL: "https://example.test/cache-live/" + asset, Size: 10}
		prev.Paths[h] = fixturePathEntry(h, asset, 0, 10)
		p := "/nix/store/" + h + "-pkg"
		closureLines = append(closureLines, p)
		payloads[p] = bytes.Repeat([]byte{byte('a' + i)}, 10)
	}
	prevPath := filepath.Join(root, "prev.json")
	writeFixtureIndex(t, prevPath, prev)

	closureFile := filepath.Join(root, "closure")
	selectedFile := filepath.Join(root, "selected")
	if err := os.WriteFile(closureFile, []byte(strings.Join(closureLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(selectedFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	outDir := filepath.Join(root, "out")
	// 3 small chunks > MaxSmallChunks(2) -> coalesce all 3 into 1 fresh chunk.
	stats, err := exportWithBackend(ExportOptions{
		PathsFile:      selectedFile,
		ClosureFile:    closureFile,
		OutputDir:      outDir,
		AssetBaseURL:   "https://example.test/cache-live",
		Prefix:         "x86-64-9-1",
		CompactPrefix:  "chunk-x86-64-",
		PublicKey:      testKey,
		SigningKey:     "unused",
		PreviousIndex:  prevPath,
		ChunkSize:      1024,
		MinLiveRatio:   0.5,
		SmallChunkSize: 100,
		MaxSmallChunks: 2,
	}, fakeBackend(payloads))
	if err != nil {
		t.Fatal(err)
	}
	if stats.Compacted != 3 || stats.CompactedChunks != 3 {
		t.Fatalf("expected all 3 small chunks compacted, got %+v", stats)
	}

	data, err := os.ReadFile(filepath.Join(outDir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := cacheindex.Parse(data, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Assets) != 1 {
		t.Fatalf("expected 1 coalesced asset, got %d: %+v", len(doc.Assets), doc.Assets)
	}
}

func TestExportCrossArchCompactionIsolationAndOrphanReclaim(t *testing.T) {
	root := t.TempDir()
	// Healthy x86 chunk holds 90 bytes for x86 (B) and 10 bytes shared with aarch64 (A).
	// Orphaned x86 chunk (200 bytes) holds only 10 bytes for aarch64 (C) and nothing else.
	prev := cacheindex.Empty(testKey, "2026-01-01T00:00:00Z")
	prev.Assets["chunk-x86-64-1-0000.bin"] = cacheindex.Asset{URL: "https://example.test/cache-live/chunk-x86-64-1-0000.bin", Size: 100}
	prev.Assets["chunk-x86-64-2-0000.bin"] = cacheindex.Asset{URL: "https://example.test/cache-live/chunk-x86-64-2-0000.bin", Size: 200}
	prev.Paths[testHashA] = fixturePathEntry(testHashA, "chunk-x86-64-1-0000.bin", 0, 10)
	prev.Paths[testHashB] = fixturePathEntry(testHashB, "chunk-x86-64-1-0000.bin", 10, 90)
	prev.Paths[testHashC] = fixturePathEntry(testHashC, "chunk-x86-64-2-0000.bin", 0, 10)
	prevPath := filepath.Join(root, "prev.json")
	writeFixtureIndex(t, prevPath, prev)

	pathA := "/nix/store/" + testHashA + "-pkg"
	pathC := "/nix/store/" + testHashC + "-pkg"
	closureFile := filepath.Join(root, "closure")
	selectedFile := filepath.Join(root, "selected")
	if err := os.WriteFile(closureFile, []byte(pathA+"\n"+pathC+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(selectedFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	outDir := filepath.Join(root, "out")
	stats, err := exportWithBackend(ExportOptions{
		PathsFile:     selectedFile,
		ClosureFile:   closureFile,
		OutputDir:     outDir,
		AssetBaseURL:  "https://example.test/cache-live",
		Prefix:        "aarch64-3-1",
		CompactPrefix: "chunk-aarch64-",
		PublicKey:     testKey,
		SigningKey:    "unused",
		PreviousIndex: prevPath,
		ChunkSize:     1024,
		MinLiveRatio:  0.5,
	}, fakeBackend(map[string][]byte{
		pathC: bytes.Repeat([]byte("c"), 10),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if stats.Reused != 1 || stats.Compacted != 1 || stats.CompactedChunks != 1 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	data, err := os.ReadFile(filepath.Join(outDir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := cacheindex.Parse(data, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := doc.Paths[testHashA].NAR.Extents[0].Asset; got != "chunk-x86-64-1-0000.bin" {
		t.Fatalf("shared path in healthy foreign chunk should be reused, got %q", got)
	}
	if got := doc.Paths[testHashC].NAR.Extents[0].Asset; got != "chunk-aarch64-3-1-0000.bin" {
		t.Fatalf("exclusively-pinned orphaned foreign chunk should be reclaimed, got %q", got)
	}
}

func TestMergePrefersNewChunkAndPrunesOldAsset(t *testing.T) {
	root := t.TempDir()
	shardA := cacheindex.Empty(testKey, "2026-01-01T00:00:00Z")
	shardA.Assets["chunk-x86-64-old-0000.bin"] = cacheindex.Asset{URL: "https://example.test/cache-live/chunk-x86-64-old-0000.bin", Size: 100}
	shardA.Paths[testHashA] = fixturePathEntry(testHashA, "chunk-x86-64-old-0000.bin", 0, 10)
	shardAPath := filepath.Join(root, "shard-aarch64.json")
	writeFixtureIndex(t, shardAPath, shardA)

	shardX := cacheindex.Empty(testKey, "2026-01-01T00:00:00Z")
	shardX.Assets["chunk-x86-64-999-1-0000.bin"] = cacheindex.Asset{URL: "https://example.test/cache-live/chunk-x86-64-999-1-0000.bin", Size: 10}
	shardX.Paths[testHashA] = fixturePathEntry(testHashA, "chunk-x86-64-999-1-0000.bin", 0, 10)
	shardXPath := filepath.Join(root, "shard-x86-64.json")
	writeFixtureIndex(t, shardXPath, shardX)

	out := filepath.Join(root, "merged.json")
	if err := MergeWithOptions(MergeOptions{
		PublicKey:   testKey,
		Output:      out,
		Inputs:      []string{shardAPath, shardXPath},
		PreferChunk: "-999-1-",
	}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	merged, err := cacheindex.Parse(data, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := merged.Paths[testHashA].NAR.Extents[0].Asset; got != "chunk-x86-64-999-1-0000.bin" {
		t.Fatalf("expected preferred chunk, got %q", got)
	}
	if _, exists := merged.Assets["chunk-x86-64-old-0000.bin"]; exists {
		t.Fatal("old unreferenced asset should have been pruned during merge")
	}
}

func TestIndexEqualAndPlanGC(t *testing.T) {
	root := t.TempDir()
	doc1 := cacheindex.Empty(testKey, "2026-01-01T00:00:00Z")
	doc1.Assets["chunk-x86-64-1-0000.bin"] = cacheindex.Asset{URL: "https://example.test/cache-live/chunk-x86-64-1-0000.bin", Size: 10}
	doc1.Paths[testHashA] = fixturePathEntry(testHashA, "chunk-x86-64-1-0000.bin", 0, 10)

	doc2 := cacheindex.Empty(testKey, "2026-01-02T00:00:00Z")
	doc2.Assets["chunk-x86-64-1-0000.bin"] = cacheindex.Asset{URL: "https://example.test/cache-live/chunk-x86-64-1-0000.bin", Size: 10}
	doc2.Paths[testHashA] = fixturePathEntry(testHashA, "chunk-x86-64-1-0000.bin", 0, 10)

	doc3 := cacheindex.Empty(testKey, "2026-01-03T00:00:00Z")
	doc3.Assets["chunk-x86-64-2-0000.bin"] = cacheindex.Asset{URL: "https://example.test/cache-live/chunk-x86-64-2-0000.bin", Size: 10}
	doc3.Paths[testHashD] = fixturePathEntry(testHashD, "chunk-x86-64-2-0000.bin", 0, 10)

	p1 := filepath.Join(root, "i1.json")
	p2 := filepath.Join(root, "i2.json")
	p3 := filepath.Join(root, "i3.json")
	writeFixtureIndex(t, p1, doc1)
	writeFixtureIndex(t, p2, doc2)
	writeFixtureIndex(t, p3, doc3)

	equal, err := IndexEqual(p1, p2)
	if err != nil || !equal {
		t.Fatalf("expected equal=true, got equal=%v err=%v", equal, err)
	}
	equal, err = IndexEqual(p1, p3)
	if err != nil || equal {
		t.Fatalf("expected equal=false, got equal=%v err=%v", equal, err)
	}
	equal, err = IndexEqual(filepath.Join(root, "missing.json"), p2)
	if err != nil || equal {
		t.Fatalf("expected missing A to return equal=false err=nil, got equal=%v err=%v", equal, err)
	}

	assetsJSON := filepath.Join(root, "assets.json")
	assetsBody := `{"assets":[
		{"name":"index.json"},
		{"name":"index.prev.json"},
		{"name":"chunk-x86-64-1-0000.bin"},
		{"name":"chunk-x86-64-2-0000.bin"},
		{"name":"chunk-x86-64-dead-0000.bin"},
		{"name":"chunk-aarch64-dead-0000.bin"}
	]}`
	if err := os.WriteFile(assetsJSON, []byte(assetsBody), 0o644); err != nil {
		t.Fatal(err)
	}

	deletable, err := PlanGC(GCPlanOptions{
		IndexPath:      p3,
		PrevIndexPath:  p1,
		AssetsJSONPath: assetsJSON,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"chunk-aarch64-dead-0000.bin", "chunk-x86-64-dead-0000.bin"}
	if !reflect.DeepEqual(deletable, want) {
		t.Fatalf("got deletable %v, want %v", deletable, want)
	}

	corruptPrev := filepath.Join(root, "corrupt.json")
	if err := os.WriteFile(corruptPrev, []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := PlanGC(GCPlanOptions{
		IndexPath:      p3,
		PrevIndexPath:  corruptPrev,
		AssetsJSONPath: assetsJSON,
	}); err == nil {
		t.Fatal("expected corrupt previous index to abort GC plan")
	}
}
