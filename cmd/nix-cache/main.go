package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	cachefilter "nixcache/internal/filter"
	"nixcache/internal/pack"
	"nixcache/internal/proxy"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "pack":
		err = runPack(os.Args[2:])
	case "export":
		err = runExport(os.Args[2:])
	case "merge":
		err = runMerge(os.Args[2:])
	case "index-equal":
		code, equalErr := runIndexEqual(os.Args[2:])
		if equalErr != nil {
			log.Print(equalErr)
			os.Exit(2)
		}
		os.Exit(code)
	case "gc-plan":
		err = runGCPlan(os.Args[2:])
	case "plan-targets":
		err = runPlanTargets(os.Args[2:])
	case "inspect":
		err = runInspect(os.Args[2:])
	case "verify-chunk":
		err = runVerifyChunk(os.Args[2:])
	case "filter-upstream":
		err = runFilter(os.Args[2:])
	case "serve":
		err = runServe(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		log.Fatal(err)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: nix-cache <filter-upstream|export|pack|merge|index-equal|gc-plan|plan-targets|inspect|verify-chunk|serve> [options]")
	os.Exit(2)
}

func runExport(arguments []string) error {
	flags := flag.NewFlagSet("export", flag.ContinueOnError)
	options := pack.ExportOptions{}
	flags.StringVar(&options.PathsFile, "paths-file", "", "selected local store paths")
	flags.StringVar(&options.ClosureFile, "closure-file", "", "optional full closure store paths for closure-scoped reuse and compaction")
	flags.StringVar(&options.OutputDir, "output", "", "output directory")
	flags.StringVar(&options.AssetBaseURL, "asset-base-url", "", "immutable release asset URL prefix")
	flags.StringVar(&options.Prefix, "prefix", "", "unique chunk name prefix")
	flags.StringVar(&options.CompactPrefix, "compact-prefix", "", "optional asset name prefix eligible for compaction")
	flags.StringVar(&options.PublicKey, "public-key", "", "binary cache public key")
	flags.StringVar(&options.SigningKey, "signing-key", "", "binary cache secret key file")
	flags.StringVar(&options.PreviousIndex, "previous-index", "", "optional previous index")
	flags.StringVar(&options.IndexName, "index-name", "index.json", "shard index filename")
	flags.StringVar(&options.Compression, "compression", "none", "NAR compression format: none or zstd")
	flags.IntVar(&options.ZstdLevel, "zstd-level", 3, "zstd compression level when --compression=zstd")
	flags.IntVar(&options.Workers, "workers", 0, "parallel compression/fetch workers (0 = auto)")
	flags.BoolVar(&options.Recompress, "recompress", false, "re-pack owned chunks whose entries use a different compression format")
	flags.StringVar(&options.ProxyURL, "proxy-url", "", "optional local proxy URL for compacting/recompressing paths not in local /nix/store")
	flags.Int64Var(&options.ChunkSize, "chunk-size", 1024*1024*1024, "release chunk size in bytes")
	flags.Float64Var(&options.MinLiveRatio, "min-live-ratio", 0.5, "compact chunks whose live byte ratio falls below this threshold (0 disables)")
	flags.Int64Var(&options.SmallChunkSize, "small-chunk-size", 128*1024*1024, "chunk size threshold in bytes for small-chunk compaction")
	flags.IntVar(&options.MaxSmallChunks, "max-small-chunks", 8, "maximum small chunks before coalescing (0 disables)")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if options.PathsFile == "" || options.OutputDir == "" || options.AssetBaseURL == "" || options.Prefix == "" || options.PublicKey == "" || options.SigningKey == "" {
		return fmt.Errorf("paths-file, output, asset-base-url, prefix, public-key, and signing-key are required")
	}
	stats, err := pack.Export(options)
	if err == nil {
		log.Printf(
			"exported %d new, %d compacted, %d recompressed (%d chunks), %d reused (compression=%s)",
			stats.Added,
			stats.Compacted,
			stats.Recompressed,
			stats.CompactedChunks,
			stats.Reused,
			options.Compression,
		)
	}
	return err
}

func runFilter(arguments []string) error {
	flags := flag.NewFlagSet("filter-upstream", flag.ContinueOnError)
	options := cachefilter.Options{}
	flags.StringVar(&options.PathsFile, "paths-file", "", "candidate store paths")
	flags.StringVar(&options.PreviousIndex, "previous-index", "", "optional previous index")
	flags.StringVar(&options.CacheURL, "cache-url", "https://cache.nixos.org", "upstream binary cache")
	flags.StringVar(&options.Output, "output", "", "selected store paths")
	flags.IntVar(&options.Workers, "workers", 32, "concurrent metadata requests")
	flags.DurationVar(&options.Timeout, "timeout", 30*time.Second, "request timeout")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if options.PathsFile == "" || options.Output == "" {
		return fmt.Errorf("paths-file and output are required")
	}
	result, err := cachefilter.Run(options)
	if err == nil {
		log.Printf(
			"selected %d paths; skipped %d already indexed and %d available from %s",
			result.Selected,
			result.AlreadyIndexed,
			result.AvailableRemote,
			options.CacheURL,
		)
	}
	return err
}

func runPack(arguments []string) error {
	flags := flag.NewFlagSet("pack", flag.ContinueOnError)
	var options pack.Options
	flags.StringVar(&options.CacheDir, "cache-dir", "", "source file binary cache")
	flags.StringVar(&options.OutputDir, "output", "", "output directory")
	flags.StringVar(&options.AssetBaseURL, "asset-base-url", "", "immutable release asset URL prefix")
	flags.StringVar(&options.Prefix, "prefix", "", "unique chunk name prefix")
	flags.StringVar(&options.PublicKey, "public-key", "", "binary cache public key")
	flags.StringVar(&options.PreviousIndex, "previous-index", "", "optional previous index")
	flags.StringVar(&options.DropFile, "drop-file", "", "store paths or hashes to exclude")
	flags.StringVar(&options.IndexName, "index-name", "index.json", "shard index filename")
	flags.Int64Var(&options.ChunkSize, "chunk-size", 1024*1024*1024, "release chunk size in bytes")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if options.CacheDir == "" || options.OutputDir == "" || options.AssetBaseURL == "" || options.Prefix == "" || options.PublicKey == "" {
		return fmt.Errorf("cache-dir, output, asset-base-url, prefix, and public-key are required")
	}
	added, skipped, err := pack.Run(options)
	if err == nil {
		log.Printf("packed %d paths; skipped %d", added, skipped)
	}
	return err
}

func runMerge(arguments []string) error {
	flags := flag.NewFlagSet("merge", flag.ContinueOnError)
	publicKey := flags.String("public-key", "", "binary cache public key")
	output := flags.String("output", "", "output index")
	preferChunk := flags.String("prefer-chunk", "", "optional chunk asset substring preferred on duplicate store hashes")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if *publicKey == "" || *output == "" || flags.NArg() == 0 {
		return fmt.Errorf("public-key, output, and at least one index are required")
	}
	return pack.MergeWithOptions(pack.MergeOptions{
		PublicKey:   *publicKey,
		Output:      *output,
		Inputs:      flags.Args(),
		PreferChunk: *preferChunk,
	})
}

func runIndexEqual(arguments []string) (int, error) {
	flags := flag.NewFlagSet("index-equal", flag.ContinueOnError)
	pathA := flags.String("a", "", "previous index file (may be absent)")
	pathB := flags.String("b", "", "candidate index file")
	if err := flags.Parse(arguments); err != nil {
		return 2, err
	}
	if *pathA == "" || *pathB == "" {
		return 2, fmt.Errorf("a and b are required")
	}
	equal, err := pack.IndexEqual(*pathA, *pathB)
	if err != nil {
		return 2, err
	}
	if equal {
		return 0, nil
	}
	return 1, nil
}

func runGCPlan(arguments []string) error {
	flags := flag.NewFlagSet("gc-plan", flag.ContinueOnError)
	options := pack.GCPlanOptions{}
	flags.StringVar(&options.IndexPath, "index", "", "active index.json path")
	flags.StringVar(&options.PrevIndexPath, "prev-index", "", "optional previous index.prev.json path")
	flags.StringVar(&options.AssetsJSONPath, "assets-json", "", "JSON file listing release assets")
	flags.StringVar(&options.Prefix, "prefix", "chunk-", "asset filename prefix eligible for deletion")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	deletable, err := pack.PlanGC(options)
	if err != nil {
		return err
	}
	for _, name := range deletable {
		fmt.Println(name)
	}
	return nil
}

func runPlanTargets(arguments []string) error {
	flags := flag.NewFlagSet("plan-targets", flag.ContinueOnError)
	options := pack.PlanTargetsOptions{}
	flags.StringVar(&options.PreviousIndex, "previous-index", "", "optional previous index.json path")
	flags.StringVar(&options.TargetsJSON, "targets-json", "", "JSON array of {target, storePath} objects")
	flags.StringVar(&options.BuildTargetsOut, "build-targets-out", "", "output JSON array of targets needing nix build")
	flags.StringVar(&options.CachedClosureOut, "cached-closure-out", "", "output file of reconstructed cached store paths")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	res, err := pack.PlanTargets(options)
	if err == nil {
		log.Printf(
			"planned %d targets: %d cached (%d private closure paths), %d to build",
			res.TotalTargets,
			res.CachedTargets,
			res.CachedClosurePaths,
			res.BuildTargets,
		)
	}
	return err
}

func runInspect(arguments []string) error {
	flags := flag.NewFlagSet("inspect", flag.ContinueOnError)
	indexPath := flags.String("index", "", "index.json path")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if *indexPath == "" {
		return fmt.Errorf("index is required")
	}
	report, err := pack.InspectIndex(*indexPath)
	if err != nil {
		return err
	}
	fmt.Print(pack.FormatIndexReport(report))
	return nil
}

func runVerifyChunk(arguments []string) error {
	flags := flag.NewFlagSet("verify-chunk", flag.ContinueOnError)
	indexPath := flags.String("index", "", "index.json path")
	chunkPath := flags.String("chunk", "", "local chunk-*.bin path")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if *indexPath == "" || *chunkPath == "" {
		return fmt.Errorf("index and chunk are required")
	}
	report, err := pack.VerifyChunk(*indexPath, *chunkPath)
	if err != nil {
		return err
	}
	log.Printf(
		"verified %s: %d paths ok (%d multi-chunk skipped), raw=%d bytes, stored=%d bytes",
		report.ChunkName,
		report.VerifiedPaths,
		report.SkippedPaths,
		report.RawBytes,
		report.StoredBytes,
	)
	return nil
}

func runServe(arguments []string) error {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	config := proxy.Config{}
	flags.StringVar(&config.Listen, "listen", "127.0.0.1:7745", "HTTP listen address")
	flags.StringVar(&config.IndexURL, "index-url", "", "latest index URL")
	flags.StringVar(&config.IndexCache, "index-cache", "", "persistent index path")
	flags.StringVar(&config.AssetURLPrefix, "asset-url-prefix", "", "allowed release asset URL prefix")
	flags.StringVar(&config.PublicKey, "public-key", "", "expected binary cache public key")
	flags.IntVar(&config.MaxDownloads, "max-downloads", 8, "maximum concurrent GitHub range requests")
	flags.DurationVar(&config.RefreshEvery, "refresh-interval", time.Hour, "index refresh interval")
	flags.DurationVar(&config.HTTPTimeout, "http-timeout", 5*time.Minute, "upstream request timeout")
	if err := flags.Parse(arguments); err != nil {
		return err
	}
	if config.IndexURL == "" || config.IndexCache == "" || config.AssetURLPrefix == "" || config.PublicKey == "" {
		return fmt.Errorf("index-url, index-cache, asset-url-prefix, and public-key are required")
	}
	server, err := proxy.New(config)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return server.ListenAndServe(ctx)
}
