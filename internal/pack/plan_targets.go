package pack

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"nixcache/internal/cacheindex"
)

type TargetSpec struct {
	Target    string `json:"target"`
	StorePath string `json:"storePath"`
}

type PlanTargetsOptions struct {
	PreviousIndex    string
	TargetsJSON      string
	BuildTargetsOut  string
	CachedClosureOut string
}

type PlanTargetsResult struct {
	TotalTargets       int
	BuildTargets       int
	CachedTargets      int
	CachedClosurePaths int
}

func PlanTargets(options PlanTargetsOptions) (PlanTargetsResult, error) {
	var result PlanTargetsResult
	if options.TargetsJSON == "" || options.BuildTargetsOut == "" || options.CachedClosureOut == "" {
		return result, errors.New("targets-json, build-targets-out, and cached-closure-out are required")
	}
	rawTargets, err := os.ReadFile(options.TargetsJSON)
	if err != nil {
		return result, fmt.Errorf("read targets json: %w", err)
	}
	var specs []TargetSpec
	if err := json.Unmarshal(rawTargets, &specs); err != nil {
		return result, fmt.Errorf("decode targets json: %w", err)
	}
	result.TotalTargets = len(specs)

	var prevDoc *cacheindex.Document
	if options.PreviousIndex != "" {
		data, err := os.ReadFile(options.PreviousIndex)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return result, fmt.Errorf("read previous index: %w", err)
			}
		} else {
			prevDoc, err = cacheindex.Parse(data, "")
			if err != nil {
				return result, fmt.Errorf("parse previous index: %w", err)
			}
		}
	}

	buildTargets := make([]string, 0, len(specs))
	visited := make(map[string]bool)
	cachedPaths := make(map[string]bool)

	for _, spec := range specs {
		if spec.Target == "" {
			continue
		}
		storeHash := storeHashFromPath(spec.StorePath)
		if prevDoc == nil || !cacheindex.ValidStoreHash(storeHash) {
			buildTargets = append(buildTargets, spec.Target)
			continue
		}
		if _, exists := prevDoc.Paths[storeHash]; !exists {
			buildTargets = append(buildTargets, spec.Target)
			continue
		}
		if err := collectIndexedClosure(prevDoc, storeHash, visited, cachedPaths); err != nil {
			return result, err
		}
		result.CachedTargets++
	}
	result.BuildTargets = len(buildTargets)

	buildJSON, err := json.Marshal(buildTargets)
	if err != nil {
		return result, fmt.Errorf("encode build targets: %w", err)
	}
	if err := writeAtomic(options.BuildTargetsOut, append(buildJSON, '\n')); err != nil {
		return result, err
	}

	sortedCached := make([]string, 0, len(cachedPaths))
	for path := range cachedPaths {
		sortedCached = append(sortedCached, path)
	}
	sort.Strings(sortedCached)
	result.CachedClosurePaths = len(sortedCached)

	var closureBytes []byte
	if len(sortedCached) > 0 {
		closureBytes = []byte(strings.Join(sortedCached, "\n") + "\n")
	}
	if err := writeAtomic(options.CachedClosureOut, closureBytes); err != nil {
		return result, err
	}
	return result, nil
}

func collectIndexedClosure(doc *cacheindex.Document, rootHash string, visited, paths map[string]bool) error {
	queue := []string{rootHash}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if visited[current] {
			continue
		}
		entry, exists := doc.Paths[current]
		if !exists {
			continue
		}
		visited[current] = true
		fields := cacheindex.ParseNarInfo(entry.NarInfo)
		storePath := strings.TrimSpace(fields["StorePath"])
		if storePath == "" {
			return fmt.Errorf("indexed narinfo for %s is missing StorePath", current)
		}
		paths[storePath] = true
		for _, ref := range cacheindex.ParseNarInfoReferences(entry.NarInfo) {
			refHash, _, _ := strings.Cut(ref, "-")
			if !visited[refHash] && cacheindex.ValidStoreHash(refHash) {
				if _, ok := doc.Paths[refHash]; ok {
					queue = append(queue, refHash)
				}
			}
		}
	}
	return nil
}
