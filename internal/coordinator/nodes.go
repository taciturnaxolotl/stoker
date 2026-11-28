package coordinator

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"tangled.org/dunkirk.sh/stoker/internal/config"
)

func (s *Server) loadNodes(ctx context.Context, sha string) (map[string]config.NodeConfig, error) {
	merged := make(map[string]config.NodeConfig, len(s.cfg.Nodes))
	if s.cfg.NodesFile != "" {
		var (
			fromFile map[string]config.NodeConfig
			err      error
		)
		if filepath.IsAbs(s.cfg.NodesFile) {
			fromFile, err = config.LoadNodesFile(s.cfg.NodesFile)
		} else {
			if sha == "" {
				sha, err = s.repo.ResolveLocal(ctx, "")
			}
			if err == nil {
				var data []byte
				data, err = s.repo.ReadFileAt(ctx, sha, s.cfg.NodesFile)
				if err == nil {
					fromFile, err = config.ParseNodesBytes(data, filepath.Ext(s.cfg.NodesFile), s.cfg.NodesFile)
				}
			}
		}
		if err != nil {
			return nil, fmt.Errorf("load nodes_file %q: %w", s.cfg.NodesFile, err)
		}
		for k, v := range fromFile {
			if v.AgentToken == "" && s.cfg.AgentToken != "" {
				v.AgentToken = s.cfg.AgentToken
			}
			merged[k] = v
		}
	}
	maps.Copy(merged, s.cfg.Nodes)
	return merged, nil
}

func (s *Server) acquireNodeLock(ctx context.Context, name string) (func(), error) {
	s.nodeLocksMu.Lock()
	sem, ok := s.nodeLocks[name]
	if !ok {
		sem = make(chan struct{}, 1)
		s.nodeLocks[name] = sem
	}
	s.nodeLocksMu.Unlock()

	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func forEachNode[T any](limit int, nodes []config.NodeConfig, fn func(config.NodeConfig) T) []T {
	results := make([]T, len(nodes))
	if len(nodes) == 0 {
		return results
	}
	if limit <= 0 {
		limit = 4
	}
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for i, node := range nodes {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, n config.NodeConfig) {
			defer wg.Done()
			defer func() { <-sem }()
			results[idx] = fn(n)
		}(i, node)
	}
	wg.Wait()
	return results
}

func selectNodes(all map[string]config.NodeConfig, requested []string) ([]config.NodeConfig, error) {
	if len(requested) == 0 {
		names := slices.Sorted(maps.Keys(all))
		out := make([]config.NodeConfig, 0, len(names))
		for _, name := range names {
			out = append(out, all[name])
		}
		return out, nil
	}
	seen := make(map[string]bool, len(requested))
	out := make([]config.NodeConfig, 0, len(requested))
	for _, name := range requested {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		node, ok := all[name]
		if !ok {
			return nil, fmt.Errorf("unknown node %q", name)
		}
		seen[name] = true
		out = append(out, node)
	}
	return out, nil
}
