package coordinator

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"tangled.org/dunkirk.sh/stoker/internal/config"
	"tangled.org/dunkirk.sh/stoker/internal/gitrepo"
	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

type activeNodeRun struct {
	info   protocol.ActiveDeploy
	cancel context.CancelFunc
	done   chan struct{}
}

func (s *Server) startNodeRun(ctx context.Context, node string, info protocol.ActiveDeploy, cancelExisting bool) (context.Context, func(), error) {
	for {
		s.activeMu.Lock()
		cur, exists := s.active[node]
		if !exists {
			runCtx, cancel := context.WithCancel(ctx)
			run := &activeNodeRun{
				info:   info,
				cancel: cancel,
				done:   make(chan struct{}),
			}
			s.active[node] = run
			s.activeMu.Unlock()

			var once sync.Once
			release := func() {
				once.Do(func() {
					cancel()
					s.activeMu.Lock()
					if s.active[node] == run {
						delete(s.active, node)
					}
					s.activeMu.Unlock()
					close(run.done)
				})
			}
			return runCtx, release, nil
		}

		curInfo := cur.info
		curCancel := cur.cancel
		curDone := cur.done
		s.activeMu.Unlock()

		if !cancelExisting {
			return nil, nil, fmt.Errorf("deploy already in progress (%s, started %s ago); pass --replace to cancel it",
				curInfo.Phase, time.Since(curInfo.StartedAt).Round(time.Second))
		}
		if curInfo.Phase == protocol.PhaseActivate || curInfo.Phase == protocol.PhaseConfirm {
			return nil, nil, fmt.Errorf("deploy is already in %s phase; cannot cancel mid-activation", curInfo.Phase)
		}

		curCancel()
		select {
		case <-curDone:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
}

func (s *Server) setNodePhase(node, deployID string, phase protocol.EventPhase) {
	s.activeMu.Lock()
	if cur, ok := s.active[node]; ok && cur.info.DeployID == deployID {
		cur.info.Phase = phase
	}
	s.activeMu.Unlock()
}

func (s *Server) activeDeployFor(node string) *protocol.ActiveDeploy {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	cur, ok := s.active[node]
	if !ok {
		return nil
	}
	cp := cur.info
	return &cp
}

// fleetNodes is the trusted fleet: nodes_file on the default branch plus configured nodes.
func (s *Server) fleetNodes(ctx context.Context) (map[string]config.NodeConfig, error) {
	var rev gitrepo.Rev
	if s.cfg.NodesFile != "" && !filepath.IsAbs(s.cfg.NodesFile) {
		var err error
		if rev, err = s.repo.ResolveDefault(ctx); err != nil {
			return nil, fmt.Errorf("load nodes_file %q: %w", s.cfg.NodesFile, err)
		}
	}
	return s.loadNodes(ctx, rev)
}

// loadNodes reads nodes_file at rev, which must be trusted to name agents
// and credentials, and merges configured nodes over it.
func (s *Server) loadNodes(ctx context.Context, rev gitrepo.Rev) (map[string]config.NodeConfig, error) {
	merged := make(map[string]config.NodeConfig, len(s.cfg.Nodes))
	if s.cfg.NodesFile != "" {
		var (
			fromFile map[string]config.NodeConfig
			err      error
		)
		if filepath.IsAbs(s.cfg.NodesFile) {
			fromFile, err = config.LoadNodesFile(s.cfg.NodesFile)
		} else {
			var data []byte
			if data, err = rev.ReadFile(ctx, s.cfg.NodesFile); err == nil {
				fromFile, err = config.ParseNodesBytes(data, filepath.Ext(s.cfg.NodesFile), s.cfg.NodesFile)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("load nodes_file %q: %w", s.cfg.NodesFile, err)
		}
		for k, v := range fromFile {
			if v.AgentToken == "" {
				v.AgentToken = s.cfg.AgentToken
			}
			merged[k] = v
		}
	}
	maps.Copy(merged, s.cfg.Nodes)
	return merged, nil
}

// diffTargets is what rev asks to evaluate: only names, systems and flake
// attrs. Agents to compare against come from the trusted fleet, by name.
func (s *Server) diffTargets(ctx context.Context, rev gitrepo.Rev, fleet map[string]config.NodeConfig) (map[string]config.NodeConfig, error) {
	if s.cfg.NodesFile == "" || filepath.IsAbs(s.cfg.NodesFile) {
		return fleet, nil
	}
	data, err := rev.ReadFile(ctx, s.cfg.NodesFile)
	if err != nil {
		return nil, fmt.Errorf("load nodes_file %q at %.12s: %w", s.cfg.NodesFile, rev.SHA, err)
	}
	targets, err := config.ParseNodeTargets(data, filepath.Ext(s.cfg.NodesFile), s.cfg.NodesFile)
	if err != nil {
		return nil, err
	}
	maps.Copy(targets, s.cfg.Nodes)
	return targets, nil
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
