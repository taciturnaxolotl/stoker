package cli

import (
	"context"
	"errors"
	"fmt"
	"os"

	"tangled.org/dunkirk.sh/stoker/internal/config"
	"tangled.org/dunkirk.sh/stoker/internal/coordinator"
	"tangled.org/dunkirk.sh/stoker/internal/nix"
	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

// deployFunc runs a deploy, streaming events, and reports whether it ended ok.
type deployFunc func(context.Context, protocol.DeployRequest, func(protocol.Event)) (bool, error)

func coordinatorDeploy(cf *clientFlags) deployFunc {
	return func(ctx context.Context, req protocol.DeployRequest, emit func(protocol.Event)) (bool, error) {
		client, err := cf.client()
		if err != nil {
			return false, err
		}
		return client.Deploy(ctx, req, emit)
	}
}

// directFlags configure a deploy that drives agents without a coordinator.
type directFlags struct {
	nodesFile string
	repoURL   string
	agentTok  string
	pushCache bool
}

func (d *directFlags) validate() error {
	if d.nodesFile == "" || d.repoURL == "" {
		return errors.New("direct deploys need --nodes-file and --repo-url")
	}
	return nil
}

func (d *directFlags) deploy(ctx context.Context, req protocol.DeployRequest, emit func(protocol.Event)) (bool, error) {
	if err := d.validate(); err != nil {
		return false, err
	}
	nodes, err := config.LoadNodesFile(d.nodesFile)
	if err != nil {
		return false, fmt.Errorf("load --nodes-file: %w", err)
	}
	srv, err := coordinator.NewServer(&config.CoordinatorConfig{
		RepoURL:               d.repoURL,
		AgentToken:            firstNonEmpty(d.agentTok, os.Getenv("STOKER_AGENT_TOKEN")),
		PushCacheOnLocalBuild: d.pushCache,
		Auth:                  config.AuthConfig{Mode: "none"},
		Nodes:                 nodes,
	}, coordinator.ServerOptions{
		Version:   Version,
		Repo:      coordinator.PassthroughRepo{},
		NixRunner: nix.NoEval{},
		History:   coordinator.NewHistoryStore("", 0),
	})
	if err != nil {
		return false, err
	}
	ok := false
	srv.Deploy(ctx, req, "direct", func(ev protocol.Event) {
		if ev.Phase == protocol.PhaseDone {
			ok = ev.Status == "ok"
		}
		emit(ev)
	})
	return ok, nil
}
