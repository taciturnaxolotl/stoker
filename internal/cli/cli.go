package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"

	"tangled.org/dunkirk.sh/stoker/internal/agent"
	"tangled.org/dunkirk.sh/stoker/internal/auth"
	"tangled.org/dunkirk.sh/stoker/internal/config"
	"tangled.org/dunkirk.sh/stoker/internal/coordinator"
	"tangled.org/dunkirk.sh/stoker/internal/nix"
	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

// Version is overridden at build time via -ldflags.
var Version = "dev"

var errSilentExit = errors.New("exit 1")

type clientFlags struct {
	coordinator string
	token       string
	asJSON      bool
}

func (f *clientFlags) bind(cmd *cobra.Command) {
	fl := cmd.Flags()
	fl.StringVarP(&f.coordinator, "coordinator", "c", "", "coordinator address (or STOKER_COORDINATOR)")
	fl.StringVar(&f.token, "token", "", "bearer token for auth.mode=token (or STOKER_TOKEN)")
	fl.BoolVar(&f.asJSON, "json", false, "output raw JSON")
}

func (f *clientFlags) client() (*CoordinatorClient, error) {
	cfg, err := LoadClientConfig()
	if err != nil {
		return nil, err
	}
	baseURL, err := ResolveCoordinatorURL(f.coordinator, cfg)
	if err != nil {
		return nil, err
	}
	tok, err := ResolveToken(f.token, cfg)
	if err != nil {
		return nil, err
	}
	return NewCoordinatorClient(baseURL, tok), nil
}

// Execute runs the stoker CLI and returns the process exit code.
func Execute(ctx context.Context) int {
	root := NewRootCmd()
	root.Version = Version
	root.SilenceUsage = true
	root.SilenceErrors = true
	root.SetHelpFunc(func(cmd *cobra.Command, _ []string) {
		renderHelp(cmd)
	})

	err := root.ExecuteContext(ctx)
	if err == nil {
		return 0
	}
	if ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return 130
	}
	if !errors.Is(err, errSilentExit) {
		w := termWriter(root.ErrOrStderr())
		_, _ = fmt.Fprintf(w, "%s %s\n", styleErr.Render("error:"), cleanError(err.Error()))
	}
	return 1
}

// NewRootCmd builds the root Cobra command tree.
func NewRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "stoker",
		Short: "Warm-store deployment orchestrator for NixOS and nix-darwin fleets",
		Long: `Stoker orchestrates NixOS and nix-darwin deployments over Tailscale (or bearer-token HTTP) with warm stores, exact derivation diffing, smart builder offloading, and watchdog rollback.

Point the CLI at your coordinator with --coordinator, STOKER_COORDINATOR, or your user config file.`,
	}

	root.AddGroup(
		&cobra.Group{ID: "client", Title: "Fleet Commands"},
		&cobra.Group{ID: "daemon", Title: "Daemon & Config"},
	)

	root.AddCommand(
		newDeployCmd(),
		newDiffCmd(),
		newStatusCmd(),
		newRollbackCmd(),
		newHistoryCmd(),
		newValidateCmd(),
		newCoordinatorCmd(),
		newAgentCmd(),
		newActivateWorkerCmd(),
		newWatchdogCmd(),
	)
	return root
}

// deployObserver follows a deploy; Close gets the error the deploy call returned, if any.
type deployObserver interface {
	HandleEvent(ev protocol.Event)
	Close(err error)
}

// jsonEvents prints each event as a JSON line.
type jsonEvents struct{ enc *json.Encoder }

func (j jsonEvents) HandleEvent(ev protocol.Event) { _ = j.enc.Encode(ev) }
func (jsonEvents) Close(error)                     {}

func newDeployCmd() *cobra.Command {
	cf := &clientFlags{}
	df := &directFlags{}
	var (
		nodes    []string
		rev      string
		dryRun   bool
		force    bool
		replace  bool
		direct   bool
		fallback bool
		ghDeploy bool
	)
	cmd := &cobra.Command{
		Use:     "deploy [node...]",
		GroupID: "client",
		Short:   "Deploy changed hosts from the configured flake",
		Example: `  stoker deploy
  stoker deploy --node web1,web2
  stoker deploy --rev main --dry-run
  stoker deploy --replace web1
  stoker deploy --direct --rev $SHA --nodes-file nodes.json --repo-url https://example.com/fleet.git`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if fallback {
				if err := df.validate(); err != nil {
					return fmt.Errorf("--fallback-direct: %w", err)
				}
			}
			out := cmd.OutOrStdout()
			var observers []deployObserver
			if cf.asJSON {
				observers = append(observers, jsonEvents{json.NewEncoder(out)})
			} else {
				observers = append(observers, newDeployUI(out))
			}
			if ghDeploy {
				if gh, err := newGHDeployments(cmd.Context(), cmd.ErrOrStderr(), rev); err != nil {
					warnGHDeployments(cmd.ErrOrStderr(), err)
				} else {
					observers = append(observers, gh)
				}
			}
			gotEvent := false
			onEvent := func(ev protocol.Event) {
				gotEvent = true
				for _, o := range observers {
					o.HandleEvent(ev)
				}
			}
			req := protocol.DeployRequest{
				Rev:              rev,
				Nodes:            slices.Concat(nodes, args),
				DryRun:           dryRun,
				Force:            force,
				CancelInProgress: replace,
			}

			deploy := coordinatorDeploy(cf)
			if direct {
				deploy = df.deploy
			}
			ok, err := deploy(cmd.Context(), req, onEvent)
			// Fall back only if the coordinator never started, so nothing deploys twice.
			if fallback && !gotEvent && protocol.IsUnreachable(err) {
				onEvent(protocol.Event{Phase: protocol.PhaseFetch, Status: "offline", Msg: "coordinator unreachable; deploying directly to agents", Error: err.Error()})
				ok, err = df.deploy(cmd.Context(), req, onEvent)
			}
			for _, o := range observers {
				o.Close(err)
			}
			if err != nil {
				return err
			}
			if !ok {
				return errSilentExit
			}
			return nil
		},
	}
	cf.bind(cmd)
	f := cmd.Flags()
	f.StringSliceVar(&nodes, "node", nil, "target node(s), comma-separated or repeatable")
	f.StringVar(&rev, "rev", "", "git branch, tag, or commit SHA (defaults to coordinator default_branch)")
	f.BoolVar(&dryRun, "dry-run", false, "evaluate and show changes without building or activating")
	f.BoolVar(&force, "force", false, "deploy even if target store path matches current system")
	f.BoolVar(&replace, "replace", false, "cancel an in-progress eval/build on the target node and supersede it")
	f.BoolVar(&direct, "direct", false, "skip the coordinator and drive agents directly (needs --rev, --nodes-file, --repo-url)")
	f.BoolVar(&fallback, "fallback-direct", false, "deploy directly to agents if the coordinator is unreachable")
	f.StringVar(&df.nodesFile, "nodes-file", "", "JSON or TOML node definitions for direct deploys")
	f.StringVar(&df.repoURL, "repo-url", "", "flake repository the agents fetch in direct deploys")
	f.StringVar(&df.agentTok, "agent-token", "", "agent bearer token for direct deploys (or STOKER_AGENT_TOKEN)")
	f.BoolVar(&df.pushCache, "push-cache", false, "have agents push what they build in direct deploys (like push_cache_on_local_build)")
	f.BoolVar(&ghDeploy, "github-deployments", false, "record each changed host as a GitHub deployment (in Actions; needs --rev and GITHUB_TOKEN)")
	cmd.MarkFlagsMutuallyExclusive("direct", "fallback-direct")
	return cmd
}

func newDiffCmd() *cobra.Command {
	cf := &clientFlags{}
	var (
		nodes       []string
		rev         string
		uncommitted bool
	)
	cmd := &cobra.Command{
		Use:     "diff [node...]",
		GroupID: "client",
		Short:   "Evaluate a revision and show which hosts would change",
		Example: `  stoker diff
  stoker diff --rev HEAD --node web1
  stoker diff --uncommitted   # this checkout, before you commit or push`,
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := cf.client()
			if err != nil {
				return err
			}
			targets := slices.Concat(nodes, args)
			diff := func() (*protocol.DiffResponse, error) {
				return client.Diff(cmd.Context(), protocol.DiffRequest{Rev: rev, Nodes: targets})
			}
			if uncommitted {
				wt, err := snapshotHere(cmd.Context(), cmd.ErrOrStderr())
				if err != nil {
					return err
				}
				diff = func() (*protocol.DiffResponse, error) {
					return diffWorktree(cmd.Context(), client, wt, targets)
				}
			}
			resp, err := withSpinner(cmd.ErrOrStderr(), !cf.asJSON, "evaluating flake diff…", diff)
			if err != nil {
				return err
			}
			if cf.asJSON {
				return writePrettyJSON(cmd.OutOrStdout(), resp)
			}
			renderDiff(cmd.OutOrStdout(), resp)
			return nil
		},
	}
	cf.bind(cmd)
	f := cmd.Flags()
	f.StringSliceVar(&nodes, "node", nil, "target node(s), comma-separated or repeatable")
	f.StringVar(&rev, "rev", "", "git branch, tag, or commit SHA")
	f.BoolVar(&uncommitted, "uncommitted", false, "diff this checkout (tracked files in git, @ in jj) before you commit or push")
	cmd.MarkFlagsMutuallyExclusive("rev", "uncommitted")
	return cmd
}

func newStatusCmd() *cobra.Command {
	cf := &clientFlags{}
	cmd := &cobra.Command{
		Use:     "status",
		GroupID: "client",
		Short:   "Show health, revision, and active state for every managed host",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := cf.client()
			if err != nil {
				return err
			}
			resp, err := withSpinner(cmd.ErrOrStderr(), !cf.asJSON, "querying fleet status…", func() (*protocol.FleetStatusResponse, error) {
				return client.Status(cmd.Context())
			})
			if err != nil {
				return err
			}
			if cf.asJSON {
				return writePrettyJSON(cmd.OutOrStdout(), resp)
			}
			renderStatus(cmd.OutOrStdout(), resp)
			return nil
		},
	}
	cf.bind(cmd)
	return cmd
}

func newRollbackCmd() *cobra.Command {
	cf := &clientFlags{}
	cmd := &cobra.Command{
		Use:     "rollback <node...>",
		GroupID: "client",
		Short:   "Roll back one or more hosts to their previous generation",
		Args:    cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := cf.client()
			if err != nil {
				return err
			}
			resp, err := withSpinner(cmd.ErrOrStderr(), !cf.asJSON, "rolling back…", func() (*protocol.RollbackResponse, error) {
				return client.Rollback(cmd.Context(), args)
			})
			if err != nil {
				return err
			}
			anyErr := false
			for _, r := range resp.Results {
				if r.Error != "" {
					anyErr = true
				}
			}
			if cf.asJSON {
				if err := writePrettyJSON(cmd.OutOrStdout(), resp); err != nil {
					return err
				}
			} else {
				renderRollback(cmd.OutOrStdout(), resp)
			}
			if anyErr {
				return errSilentExit
			}
			return nil
		},
	}
	cf.bind(cmd)
	return cmd
}

func newHistoryCmd() *cobra.Command {
	cf := &clientFlags{}
	var (
		node  string
		limit int
	)
	cmd := &cobra.Command{
		Use:     "history",
		GroupID: "client",
		Short:   "Show recent fleet deployment history",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := cf.client()
			if err != nil {
				return err
			}
			entries, err := withSpinner(cmd.ErrOrStderr(), !cf.asJSON, "fetching history…", func() ([]protocol.HistoryEntry, error) {
				return client.History(cmd.Context(), node, limit)
			})
			if err != nil {
				return err
			}
			if cf.asJSON {
				return writePrettyJSON(cmd.OutOrStdout(), entries)
			}
			renderHistory(cmd.OutOrStdout(), entries)
			return nil
		},
	}
	cf.bind(cmd)
	f := cmd.Flags()
	f.StringVar(&node, "node", "", "filter history by node name")
	f.IntVar(&limit, "limit", 20, "maximum entries to show")
	return cmd
}

func newValidateCmd() *cobra.Command {
	var (
		coordPath string
		agentPath string
	)
	cmd := &cobra.Command{
		Use:     "validate",
		GroupID: "daemon",
		Short:   "Validate a coordinator or agent TOML configuration file",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if coordPath == "" && agentPath == "" {
				return errors.New("pass --coordinator-config and/or --agent-config")
			}
			tw := termWriter(cmd.OutOrStdout())
			if coordPath != "" {
				cfg, err := config.LoadCoordinatorConfig(coordPath)
				if err != nil {
					return err
				}
				renderValidLine(tw, fmt.Sprintf("coordinator config %s (%d inline nodes, auth=%s)", coordPath, len(cfg.Nodes), cfg.Auth.Mode))
			}
			if agentPath != "" {
				cfg, err := config.LoadAgentConfig(agentPath)
				if err != nil {
					return err
				}
				renderValidLine(tw, fmt.Sprintf("agent config %s (platform=%s, system=%s, auth=%s)", agentPath, cfg.Platform, cfg.System, cfg.Auth.Mode))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&coordPath, "coordinator-config", "", "path to coordinator.toml")
	cmd.Flags().StringVar(&agentPath, "agent-config", "", "path to agent.toml")
	return cmd
}

func newCoordinatorCmd() *cobra.Command {
	var cfgPath string
	cmd := &cobra.Command{
		Use:     "coordinator",
		GroupID: "daemon",
		Short:   "Run the stoker coordinator daemon",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.LoadCoordinatorConfig(cfgPath)
			if err != nil {
				return err
			}
			srv, err := coordinator.NewServer(cfg, coordinator.ServerOptions{Version: Version})
			if err != nil {
				return err
			}
			runCtx, cancel := context.WithCancel(cmd.Context())
			defer cancel()
			if watchPath := os.Getenv("STOKER_RESTART_WATCH_FILE"); watchPath != "" {
				startSelfUpgradeWatch(runCtx, watchPath, 2*time.Second, srv.IsBusy, cmd.ErrOrStderr(), func() {
					fmt.Fprintf(cmd.ErrOrStderr(), "[stoker-coordinator] %s changed and no deploys are active; exiting for systemd restart\n", watchPath)
					cancel()
				})
			}
			return serveHTTP(runCtx, "coordinator", cfg.ListenAddr, cfg.ListenPort, srv.Handler(), cmd.ErrOrStderr())
		},
	}
	cmd.Flags().StringVar(&cfgPath, "config", "/etc/stoker/coordinator.toml", "path to coordinator config")
	return cmd
}

func newAgentCmd() *cobra.Command {
	var cfgPath string
	cmd := &cobra.Command{
		Use:     "agent",
		GroupID: "daemon",
		Short:   "Run the stoker host agent daemon",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.LoadAgentConfig(cfgPath)
			if err != nil {
				return err
			}
			srv, err := agent.NewServer(cfg, agent.ServerOptions{Version: Version})
			if err != nil {
				return err
			}
			go srv.PushQueued(cmd.Context(), daemonLogger("agent", cmd.ErrOrStderr()))
			return serveHTTP(cmd.Context(), "agent", cfg.ListenAddr, cfg.ListenPort, srv.Handler(), cmd.ErrOrStderr())
		},
	}
	cmd.Flags().StringVar(&cfgPath, "config", "/etc/stoker/agent.toml", "path to agent config")
	return cmd
}

func newActivateWorkerCmd() *cobra.Command {
	var (
		stateDir   string
		persistDir string
		platName   string
		timeout    time.Duration
		selfBin    string
	)
	cmd := &cobra.Command{
		Use:    "activate-worker",
		Short:  "Internal detached activation worker",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			bin := selfBin
			if bin == "" {
				var err error
				bin, err = os.Executable()
				if err != nil {
					return err
				}
			}
			plat, err := agent.NewPlatform(platName)
			if err != nil {
				return err
			}
			state := agent.NewStateStore(stateDir, persistDir)
			return agent.RunActivate(cmd.Context(), state, plat, nix.NewCLIRunner(), bin, timeout, cmd.ErrOrStderr())
		},
	}
	f := cmd.Flags()
	f.StringVar(&stateDir, "state-dir", "/run/stoker", "ephemeral state directory")
	f.StringVar(&persistDir, "persist-dir", "/var/lib/stoker", "persistent state directory")
	f.StringVar(&platName, "platform", "nixos", "platform (nixos or darwin)")
	f.DurationVar(&timeout, "activation-timeout", 240*time.Second, "activation timeout")
	f.StringVar(&selfBin, "self-bin", "", "path to stoker binary")
	return cmd
}

func newWatchdogCmd() *cobra.Command {
	var (
		stateDir   string
		persistDir string
		platName   string
		deployID   string
	)
	cmd := &cobra.Command{
		Use:    "watchdog",
		Short:  "Internal dead-man's switch rollback watchdog",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if deployID == "" {
				return errors.New("--deploy-id is required")
			}
			plat, err := agent.NewPlatform(platName)
			if err != nil {
				return err
			}
			state := agent.NewStateStore(stateDir, persistDir)
			return agent.RunWatchdog(cmd.Context(), state, plat, deployID, 500*time.Millisecond, cmd.ErrOrStderr())
		},
	}
	f := cmd.Flags()
	f.StringVar(&stateDir, "state-dir", "/run/stoker", "ephemeral state directory")
	f.StringVar(&persistDir, "persist-dir", "/var/lib/stoker", "persistent state directory")
	f.StringVar(&platName, "platform", "nixos", "platform (nixos or darwin)")
	f.StringVar(&deployID, "deploy-id", "", "deploy ID to watch")
	return cmd
}

func daemonLogger(role string, out io.Writer) *log.Logger {
	return log.New(out, fmt.Sprintf("[stoker-%s] ", role), log.LstdFlags)
}

func serveHTTP(ctx context.Context, role, listenAddr string, port int, handler http.Handler, logOut io.Writer) error {
	logger := daemonLogger(role, logOut)
	listeners, err := auth.ListenTailscale(ctx, listenAddr, port)
	if err != nil {
		return err
	}
	if len(listeners) == 0 {
		return errors.New("no listen addresses available")
	}

	httpSrv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 15 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	g, gctx := errgroup.WithContext(ctx)
	for _, ln := range listeners {
		logger.Printf("listening on %s", ln.Addr())
		g.Go(func() error {
			if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		})
	}

	g.Go(func() error {
		<-gctx.Done()
		if ctx.Err() != nil {
			logger.Printf("shutting down")
			shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := httpSrv.Shutdown(shutCtx); err != nil {
				_ = httpSrv.Close()
				return fmt.Errorf("graceful shutdown: %w", err)
			}
			return nil
		}
		_ = httpSrv.Close()
		for _, ln := range listeners {
			_ = ln.Close()
		}
		return nil
	})

	return g.Wait()
}

func writePrettyJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// startSelfUpgradeWatch snapshots path's resolved symlink target synchronously,
// then polls in the background and invokes onRestart once it changes and isBusy() is false.
func startSelfUpgradeWatch(ctx context.Context, path string, interval time.Duration, isBusy func() bool, logOut io.Writer, onRestart func()) {
	initial, err := filepath.EvalSymlinks(path)
	if err != nil || initial == "" {
		if logOut != nil {
			fmt.Fprintf(logOut, "[stoker-coordinator] self-upgrade watch disabled for %s: %v\n", path, err)
		}
		return
	}
	if logOut != nil {
		fmt.Fprintf(logOut, "[stoker-coordinator] watching %s -> %s\n", path, initial)
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		changed := false
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !changed {
					cur, err := filepath.EvalSymlinks(path)
					if err == nil && cur != "" && cur != initial {
						changed = true
					}
				}
				if changed && !isBusy() {
					onRestart()
					return
				}
			}
		}
	}()
}
