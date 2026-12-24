package cacheindex

import "testing"

const testHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func validDocument() *Document {
	return &Document{
		Version:   Version,
		StoreDir:  "/nix/store",
		PublicKey: "cache:test",
		Assets: map[string]Asset{
			"chunk": {URL: "https://example.test/chunk", Size: 10},
		},
		Paths: map[string]PathEntry{
			testHash: {
				NarInfo: "URL: nar/" + testHash + ".nar\nCompression: none\nFileSize: 6\nNarSize: 6\nSig: cache:fixture\n",
				NAR: NAR{
					Size:    6,
					Extents: []Extent{{Asset: "chunk", Offset: 2, Length: 6}},
				},
			},
		},
	}
}

func TestValidateRejectsOutOfBoundsExtent(t *testing.T) {
	document := validDocument()
	entry := document.Paths[testHash]
	entry.NAR.Extents[0].Length = 9
	document.Paths[testHash] = entry
	if err := document.Validate(""); err == nil {
		t.Fatal("expected out-of-bounds extent to fail validation")
	}
}

func TestValidateRestrictsAssetURLs(t *testing.T) {
	document := validDocument()
	if err := document.Validate("https://github.com/divyam234/nix-cache/releases/download/"); err == nil {
		t.Fatal("expected URL outside prefix to fail validation")
	}
}

func TestPruneUnusedAssetsRemovesUnreferencedOnly(t *testing.T) {
	document := validDocument()
	document.Assets["unused"] = Asset{URL: "https://example.test/unused", Size: 20}
	if removed := document.PruneUnusedAssets(); removed != 1 {
		t.Fatalf("removed %d assets, want 1", removed)
	}
	if _, exists := document.Assets["unused"]; exists {
		t.Fatal("unused asset was not pruned")
	}
	if _, exists := document.Assets["chunk"]; !exists {
		t.Fatal("referenced asset was pruned")
	}
}

func TestEqualContentIgnoresGeneratedAt(t *testing.T) {
	first := validDocument()
	first.GeneratedAt = "2026-01-01T00:00:00Z"
	second := validDocument()
	second.GeneratedAt = "2026-12-24T00:00:00Z"
	if !first.EqualContent(second) {
		t.Fatal("expected documents differing only in GeneratedAt to be equal")
	}
	entry := second.Paths[testHash]
	entry.NAR.Extents = []Extent{{Asset: "chunk", Offset: 1, Length: 6}}
	second.Paths[testHash] = entry
	if first.EqualContent(second) {
		t.Fatal("expected documents with different extents not to be equal")
	}
}
