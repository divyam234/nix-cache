package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"nixcache/internal/cacheindex"
)

var (
	narInfoPath = regexp.MustCompile(`^/([0-9abcdfghijklmnpqrsvwxyz]{32})\.narinfo$`)
	narPath     = regexp.MustCompile(`^/nar/([0-9abcdfghijklmnpqrsvwxyz]{32})\.nar(\.zst)?$`)
)

type Config struct {
	Listen         string
	IndexURL       string
	IndexCache     string
	AssetURLPrefix string
	PublicKey      string
	MaxDownloads   int
	RefreshEvery   time.Duration
	HTTPTimeout    time.Duration
}

type indexStore struct {
	url         string
	cacheFile   string
	assetPrefix string
	publicKey   string
	client      *http.Client
	mu          sync.RWMutex
	current     *cacheindex.Document
	refreshMu   sync.Mutex
	etag        string
	lastResult  RefreshResult
}

type RefreshResult struct {
	SHA256      string `json:"sha256"`
	GeneratedAt string `json:"generated_at"`
	Paths       int    `json:"paths"`
}

type Server struct {
	config Config
	index  *indexStore
	ranges *rangeSource
	http   *http.Server
}

func New(config Config) (*Server, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = max(32, config.MaxDownloads*2)
	transport.MaxIdleConnsPerHost = max(16, config.MaxDownloads)
	transport.IdleConnTimeout = 90 * time.Second
	client := &http.Client{Transport: transport, Timeout: config.HTTPTimeout}
	ranges, err := newRangeSource(client, config.MaxDownloads)
	if err != nil {
		return nil, err
	}
	store := &indexStore{
		url:         config.IndexURL,
		cacheFile:   config.IndexCache,
		assetPrefix: config.AssetURLPrefix,
		publicKey:   config.PublicKey,
		client:      client,
	}
	if err := store.load(); err != nil {
		return nil, err
	}
	server := &Server{config: config, index: store, ranges: ranges}
	server.http = &http.Server{
		Addr:              config.Listen,
		Handler:           server,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
	return server, nil
}

func (server *Server) ListenAndServe(ctx context.Context) error {
	go server.refresh(ctx)
	go func() {
		<-ctx.Done()
		shutdownContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = server.http.Shutdown(shutdownContext)
	}()
	err := server.http.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (server *Server) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	switch {
	case request.URL.Path == "/nix-cache-info":
		writeBytes(response, request, "text/x-nix-cache-info", []byte("StoreDir: /nix/store\nWantMassQuery: 1\nPriority: 30\n"))
	case request.URL.Path == "/healthz":
		writeBytes(response, request, "text/plain", []byte("ok\n"))
	case request.URL.Path == "/-/refresh":
		server.handleRefresh(response, request)
	case narInfoPath.MatchString(request.URL.Path):
		storeHash := narInfoPath.FindStringSubmatch(request.URL.Path)[1]
		path, exists := server.index.get().Paths[storeHash]
		if !exists {
			http.NotFound(response, request)
			return
		}
		writeBytes(response, request, "text/x-nix-narinfo", []byte(path.NarInfo))
	case narPath.MatchString(request.URL.Path):
		storeHash := narPath.FindStringSubmatch(request.URL.Path)[1]
		document := server.index.get()
		path, exists := document.Paths[storeHash]
		if !exists {
			http.NotFound(response, request)
			return
		}
		if urlField := cacheindex.ParseNarInfo(path.NarInfo)["URL"]; urlField != "" && "/"+urlField != request.URL.Path {
			http.NotFound(response, request)
			return
		}
		server.serveNAR(response, request, document, path)
	default:
		http.NotFound(response, request)
	}
}

func (server *Server) handleRefresh(response http.ResponseWriter, request *http.Request) {
	response.Header().Set("Cache-Control", "no-store")
	if request.Method != http.MethodPost {
		response.Header().Set("Allow", http.MethodPost)
		http.Error(response, "use POST to refresh the index", http.StatusMethodNotAllowed)
		return
	}
	result, err := server.index.refresh(request.Context())
	if err != nil {
		http.Error(response, "index refresh failed; retaining current index: "+err.Error(), http.StatusBadGateway)
		return
	}
	response.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(response).Encode(result)
}

func (server *Server) serveNAR(response http.ResponseWriter, request *http.Request, document *cacheindex.Document, path cacheindex.PathEntry) {
	contentType := "application/x-nix-nar"
	if strings.HasSuffix(request.URL.Path, ".zst") {
		contentType = "application/zstd"
	}
	response.Header().Set("Content-Type", contentType)
	response.Header().Set("Content-Length", fmt.Sprint(path.NAR.Size))
	if request.Method == http.MethodHead {
		return
	}
	if request.Method != http.MethodGet {
		response.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	first := true
	for _, extent := range path.NAR.Extents {
		asset := document.Assets[extent.Asset]
		written, err := server.ranges.copy(request.Context(), response, asset.URL, extent.Offset, extent.Length, asset.Size)
		if err != nil {
			if first && written == 0 {
				response.Header().Del("Content-Length")
				http.Error(response, err.Error(), http.StatusBadGateway)
			} else {
				log.Printf("stream %s failed: %v", request.URL.Path, err)
			}
			return
		}
		first = false
	}
}

func writeBytes(response http.ResponseWriter, request *http.Request, contentType string, data []byte) {
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		response.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	response.Header().Set("Content-Type", contentType)
	response.Header().Set("Content-Length", fmt.Sprint(len(data)))
	response.Header().Set("Cache-Control", "public, max-age=60")
	if request.Method == http.MethodGet {
		_, _ = response.Write(data)
	}
}

func (store *indexStore) load() error {
	if _, err := store.refresh(context.Background()); err == nil {
		return nil
	} else {
		log.Printf("remote index unavailable: %v", err)
	}
	data, err := os.ReadFile(store.cacheFile)
	if err != nil {
		return fmt.Errorf("no remote or cached index is available: %w", err)
	}
	document, err := cacheindex.Parse(data, store.assetPrefix)
	if err != nil {
		return fmt.Errorf("parse cached index: %w", err)
	}
	if document.PublicKey != store.publicKey {
		return fmt.Errorf("cached index public key does not match configured key")
	}
	store.current = document
	store.lastResult = RefreshResult{
		SHA256:      fmt.Sprintf("%x", sha256.Sum256(data)),
		GeneratedAt: document.GeneratedAt,
		Paths:       len(document.Paths),
	}
	return nil
}

func (store *indexStore) refresh(ctx context.Context) (RefreshResult, error) {
	// Manual and scheduled refreshes must publish in fetch order, not race.
	store.refreshMu.Lock()
	defer store.refreshMu.Unlock()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, store.url, nil)
	if err != nil {
		return RefreshResult{}, fmt.Errorf("create index request: %w", err)
	}
	if store.etag != "" {
		request.Header.Set("If-None-Match", store.etag)
	}
	response, err := store.client.Do(request)
	if err != nil {
		return RefreshResult{}, fmt.Errorf("download index: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotModified {
		if store.etag == "" || store.get() == nil {
			return RefreshResult{}, fmt.Errorf("download index: unexpected status 304 without cached index")
		}
		if etag := response.Header.Get("ETag"); etag != "" {
			store.etag = etag
		}
		return store.lastResult, nil
	}
	if response.StatusCode != http.StatusOK {
		return RefreshResult{}, fmt.Errorf("download index: status %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 128*1024*1024))
	if err != nil {
		return RefreshResult{}, fmt.Errorf("read index: %w", err)
	}
	document, err := cacheindex.Parse(data, store.assetPrefix)
	if err != nil {
		return RefreshResult{}, err
	}
	if document.PublicKey != store.publicKey {
		return RefreshResult{}, fmt.Errorf("remote index public key does not match configured key")
	}
	if err := os.MkdirAll(filepath.Dir(store.cacheFile), 0o750); err != nil {
		return RefreshResult{}, fmt.Errorf("create index cache directory: %w", err)
	}
	temporary, err := os.CreateTemp(filepath.Dir(store.cacheFile), ".index-*")
	if err != nil {
		return RefreshResult{}, fmt.Errorf("create temporary index: %w", err)
	}
	temporaryName := temporary.Name()
	defer os.Remove(temporaryName)
	if _, err := temporary.Write(data); err != nil {
		temporary.Close()
		return RefreshResult{}, fmt.Errorf("write index: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return RefreshResult{}, fmt.Errorf("sync index: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return RefreshResult{}, fmt.Errorf("close index: %w", err)
	}
	if err := os.Rename(temporaryName, store.cacheFile); err != nil {
		return RefreshResult{}, fmt.Errorf("publish index: %w", err)
	}
	store.mu.Lock()
	store.current = document
	store.mu.Unlock()
	result := RefreshResult{
		SHA256:      fmt.Sprintf("%x", sha256.Sum256(data)),
		GeneratedAt: document.GeneratedAt,
		Paths:       len(document.Paths),
	}
	store.etag = response.Header.Get("ETag")
	store.lastResult = result
	return result, nil
}

func (store *indexStore) get() *cacheindex.Document {
	store.mu.RLock()
	defer store.mu.RUnlock()
	return store.current
}

func (server *Server) refresh(ctx context.Context) {
	ticker := time.NewTicker(server.config.RefreshEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := server.index.refresh(ctx); err != nil {
				log.Printf("index refresh failed; retaining current index: %v", err)
			}
		}
	}
}

func FreeListenAddress() (string, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer listener.Close()
	return listener.Addr().String(), nil
}
