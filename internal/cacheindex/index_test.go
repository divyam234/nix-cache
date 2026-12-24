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

func TestValidateAcceptsZstdAndRejectsMismatches(t *testing.T) {
	doc := &Document{
		Version:   Version,
		StoreDir:  "/nix/store",
		PublicKey: "cache:test",
		Assets: map[string]Asset{
			"chunk": {URL: "https://example.test/chunk", Size: 10},
		},
		Paths: map[string]PathEntry{
			testHash: {
				NarInfo: "StorePath: /nix/store/" + testHash + "-pkg\n" +
					"URL: nar/" + testHash + ".nar.zst\n" +
					"Compression: zstd\n" +
					"FileHash: sha256-compressed\n" +
					"FileSize: 4\n" +
					"NarHash: sha256-raw\n" +
					"NarSize: 100\n" +
					"References: " + testHash + "-pkg\n" +
					"Sig: cache:fixture\n",
				NAR: NAR{
					Size:     4,
					FileHash: "sha256-compressed",
					Extents:  []Extent{{Asset: "chunk", Offset: 0, Length: 4}},
				},
			},
		},
	}
	if err := doc.Validate(""); err != nil {
		t.Fatalf("expected valid zstd document, got %v", err)
	}

	// Wrong URL extension for zstd
	badURL := *doc
	badURL.Paths = map[string]PathEntry{testHash: doc.Paths[testHash]}
	entry := badURL.Paths[testHash]
	entry.NarInfo = "URL: nar/" + testHash + ".nar\nCompression: zstd\nFileSize: 4\nNarSize: 100\nSig: cache:fixture\n"
	badURL.Paths[testHash] = entry
	if err := badURL.Validate(""); err == nil {
		t.Fatal("expected zstd entry with .nar URL to fail validation")
	}

	// Unsupported compression
	badComp := *doc
	badComp.Paths = map[string]PathEntry{testHash: doc.Paths[testHash]}
	entry = badComp.Paths[testHash]
	entry.NarInfo = "URL: nar/" + testHash + ".nar.xz\nCompression: xz\nFileSize: 4\nNarSize: 100\nSig: cache:fixture\n"
	badComp.Paths[testHash] = entry
	if err := badComp.Validate(""); err == nil {
		t.Fatal("expected unsupported compression to fail validation")
	}

	// RewriteNarInfoTransfer
	rewritten, err := RewriteNarInfoTransfer(doc.Paths[testHash].NarInfo, testHash, "none", "sha256-raw", 100)
	if err != nil {
		t.Fatal(err)
	}
	fields := ParseNarInfo(rewritten)
	if fields["URL"] != "nar/"+testHash+".nar" || fields["Compression"] != "none" || fields["FileHash"] != "sha256-raw" || fields["FileSize"] != "100" {
		t.Fatalf("unexpected rewritten fields: %+v", fields)
	}
	refs := ParseNarInfoReferences(rewritten)
	if len(refs) != 1 || refs[0] != testHash+"-pkg" {
		t.Fatalf("unexpected references: %v", refs)
	}
}
