package cacheindex

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const Version = 1

type Document struct {
	Version     int                  `json:"version"`
	GeneratedAt string               `json:"generated_at"`
	StoreDir    string               `json:"store_dir"`
	PublicKey   string               `json:"public_key"`
	Assets      map[string]Asset     `json:"assets"`
	Paths       map[string]PathEntry `json:"paths"`
}

type Asset struct {
	URL  string `json:"url"`
	Size int64  `json:"size"`
}

type PathEntry struct {
	NarInfo string `json:"narinfo"`
	NAR     NAR    `json:"nar"`
}

type NAR struct {
	Size     int64    `json:"size"`
	FileHash string   `json:"file_hash"`
	Extents  []Extent `json:"extents"`
}

type Extent struct {
	Asset  string `json:"asset"`
	Offset int64  `json:"offset"`
	Length int64  `json:"length"`
}

func Empty(publicKey, generatedAt string) *Document {
	return &Document{
		Version:     Version,
		GeneratedAt: generatedAt,
		StoreDir:    "/nix/store",
		PublicKey:   publicKey,
		Assets:      make(map[string]Asset),
		Paths:       make(map[string]PathEntry),
	}
}

func Parse(data []byte, assetURLPrefix string) (*Document, error) {
	var document Document
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&document); err != nil {
		return nil, fmt.Errorf("decode index: %w", err)
	}
	if err := document.Validate(assetURLPrefix); err != nil {
		return nil, err
	}
	return &document, nil
}

func (document *Document) Validate(assetURLPrefix string) error {
	if document.Version != Version {
		return fmt.Errorf("unsupported index version %d", document.Version)
	}
	if document.StoreDir != "/nix/store" {
		return errors.New("index StoreDir must be /nix/store")
	}
	keyName, _, found := strings.Cut(document.PublicKey, ":")
	if !found || keyName == "" {
		return errors.New("index public key is invalid")
	}
	if document.Assets == nil || document.Paths == nil {
		return errors.New("assets and paths must be objects")
	}
	for name, asset := range document.Assets {
		if name == "" || asset.URL == "" || asset.Size < 0 {
			return fmt.Errorf("invalid asset %q", name)
		}
		if assetURLPrefix != "" && !strings.HasPrefix(asset.URL, assetURLPrefix) {
			return fmt.Errorf("asset %q URL is outside the allowed prefix", name)
		}
	}
	for storeHash, path := range document.Paths {
		if !ValidStoreHash(storeHash) {
			return fmt.Errorf("invalid store hash %q", storeHash)
		}
		fields := ParseNarInfo(path.NarInfo)
		compression := fields["Compression"]
		if !SupportedCompression(compression) {
			return fmt.Errorf("unsupported compression %q for %s", compression, storeHash)
		}
		wantURL := ExpectedNARURL(storeHash, compression)
		if fields["URL"] != wantURL {
			return fmt.Errorf("narinfo URL mismatch for %s: got %q, want %q", storeHash, fields["URL"], wantURL)
		}
		if !HasSignatureFromKey(path.NarInfo, keyName) {
			return fmt.Errorf("narinfo is not signed by %s for %s", keyName, storeHash)
		}
		if path.NAR.Size < 0 || len(path.NAR.Extents) == 0 {
			return fmt.Errorf("invalid NAR metadata for %s", storeHash)
		}
		fileSize, err := strconv.ParseInt(fields["FileSize"], 10, 64)
		if err != nil || fileSize != path.NAR.Size {
			return fmt.Errorf("narinfo FileSize mismatch for %s", storeHash)
		}
		narSize, err := strconv.ParseInt(fields["NarSize"], 10, 64)
		if err != nil || narSize < 0 || (compression == "none" && narSize != path.NAR.Size) {
			return fmt.Errorf("narinfo NarSize mismatch for %s", storeHash)
		}
		if path.NAR.FileHash != "" && fields["FileHash"] != "" && fields["FileHash"] != path.NAR.FileHash {
			return fmt.Errorf("narinfo FileHash mismatch for %s", storeHash)
		}
		var total int64
		for _, extent := range path.NAR.Extents {
			asset, exists := document.Assets[extent.Asset]
			if !exists {
				return fmt.Errorf("unknown asset %q for %s", extent.Asset, storeHash)
			}
			if extent.Offset < 0 || extent.Length <= 0 || extent.Offset+extent.Length > asset.Size {
				return fmt.Errorf("invalid extent in asset %q for %s", extent.Asset, storeHash)
			}
			total += extent.Length
		}
		if total != path.NAR.Size {
			return fmt.Errorf("extent size mismatch for %s: got %d, want %d", storeHash, total, path.NAR.Size)
		}
	}
	return nil
}

func ValidStoreHash(value string) bool {
	if len(value) != 32 {
		return false
	}
	for _, character := range value {
		if !strings.ContainsRune("0123456789abcdfghijklmnpqrsvwxyz", character) {
			return false
		}
	}
	return true
}

func (document *Document) Marshal() ([]byte, error) {
	data, err := json.Marshal(document)
	if err != nil {
		return nil, fmt.Errorf("encode index: %w", err)
	}
	return append(data, '\n'), nil
}

func (document *Document) PruneUnusedAssets() int {
	used := make(map[string]bool, len(document.Assets))
	for _, entry := range document.Paths {
		for _, extent := range entry.NAR.Extents {
			used[extent.Asset] = true
		}
	}
	removed := 0
	for name := range document.Assets {
		if !used[name] {
			delete(document.Assets, name)
			removed++
		}
	}
	return removed
}

func (document *Document) EqualContent(other *Document) bool {
	if document == nil || other == nil {
		return document == other
	}
	if document.Version != other.Version ||
		document.StoreDir != other.StoreDir ||
		document.PublicKey != other.PublicKey ||
		len(document.Assets) != len(other.Assets) ||
		len(document.Paths) != len(other.Paths) {
		return false
	}
	for name, asset := range document.Assets {
		if otherAsset, ok := other.Assets[name]; !ok || otherAsset != asset {
			return false
		}
	}
	for storeHash, entry := range document.Paths {
		otherEntry, ok := other.Paths[storeHash]
		if !ok ||
			entry.NarInfo != otherEntry.NarInfo ||
			entry.NAR.Size != otherEntry.NAR.Size ||
			entry.NAR.FileHash != otherEntry.NAR.FileHash ||
			len(entry.NAR.Extents) != len(otherEntry.NAR.Extents) {
			return false
		}
		for i, extent := range entry.NAR.Extents {
			if extent != otherEntry.NAR.Extents[i] {
				return false
			}
		}
	}
	return true
}

func SupportedCompression(compression string) bool {
	return compression == "none" || compression == "zstd"
}

func ExpectedNARURL(storeHash, compression string) string {
	if compression == "zstd" {
		return "nar/" + storeHash + ".nar.zst"
	}
	return "nar/" + storeHash + ".nar"
}

func ParseNarInfo(text string) map[string]string {
	fields := make(map[string]string)
	for _, line := range strings.Split(text, "\n") {
		if name, value, found := strings.Cut(line, ": "); found {
			fields[name] = value
		}
	}
	return fields
}

func EntryCompression(narInfo string) string {
	return ParseNarInfo(narInfo)["Compression"]
}

func HasSignatureFromKey(narInfo, keyName string) bool {
	prefix := "Sig: " + keyName + ":"
	for _, line := range strings.Split(narInfo, "\n") {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

func ParseNarInfoReferences(narInfo string) []string {
	value := strings.TrimSpace(ParseNarInfo(narInfo)["References"])
	if value == "" {
		return nil
	}
	return strings.Fields(value)
}

func RewriteNarInfoTransfer(narInfo, storeHash, compression, fileHash string, fileSize int64) (string, error) {
	if !SupportedCompression(compression) {
		return "", fmt.Errorf("unsupported compression %q", compression)
	}
	lines := strings.Split(strings.TrimSuffix(narInfo, "\n"), "\n")
	var foundURL, foundCompression, foundFileHash, foundFileSize bool
	for i, line := range lines {
		switch {
		case strings.HasPrefix(line, "URL: "):
			lines[i] = "URL: " + ExpectedNARURL(storeHash, compression)
			foundURL = true
		case strings.HasPrefix(line, "Compression: "):
			lines[i] = "Compression: " + compression
			foundCompression = true
		case strings.HasPrefix(line, "FileHash: "):
			lines[i] = "FileHash: " + fileHash
			foundFileHash = true
		case strings.HasPrefix(line, "FileSize: "):
			lines[i] = fmt.Sprintf("FileSize: %d", fileSize)
			foundFileSize = true
		}
	}
	if !foundURL || !foundCompression || !foundFileHash || !foundFileSize {
		return "", errors.New("narinfo is missing transfer fields")
	}
	return strings.Join(lines, "\n") + "\n", nil
}
