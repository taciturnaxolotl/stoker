package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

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

func Run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var err error
	switch args[0] {
	case "deploy":
		err = cmdDeploy(ctx, args[1:], stdout, stderr)
	case "diff":
		err = cmdDiff(ctx, args[1:], stdout, stderr)
	case "status":
		err = cmdStatus(ctx, args[1:], stdout, stderr)
	case "rollback":
		err = cmdRollback(ctx, args[1:], stdout, stderr)
	case "history":
		err = cmdHistory(ctx, args[1:], stdout, stderr)
	case "coordinator":
		err = cmdCoordinator(ctx, args[1:], stderr)
	case "agent":
		err = cmdAgent(ctx, args[1:], stderr)
	case "activate-worker":
		err = cmdActivateWorker(ctx, args[1:], stderr)
	case "watchdog":
		err = cmdWatchdog(ctx, args[1:], stderr)
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "stoker %s\n", Version)
		return 0
	case "help", "--help", "-h":
		printUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n", args[0])
		printUsage(stderr)
		return 2
	}

	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		if ctx.Err() != nil && errors.Is(err, context.Canceled) {
			fmt.Fprintln(stderr, "interrupted")
			return 130
		}
		if !errors.Is(err, errSilentExit) {
			fmt.Fprintf(stderr, "error: %v\n", err)
		}
		return 1
	}
	return 0
}

var errSilentExit = errors.New("exit 1")

func printUsage(w io.Writer) {
	fmt.Fprint(w, `stoker - warm-store deployment orchestrator for NixOS and nix-darwin

Usage:
  stoker deploy       [--coordinator URL] [--node a,b] [--rev REF] [--dry-run] [--force] [--json]
  stoker diff         [--coordinator URL] [--node a,b] [--rev REF] [--json]
  stoker status       [--coordinator URL] [--json]
  stoker rollback     [--coordinator URL] [--json] <node...>
  stoker history      [--coordinator URL] [--node NAME] [--limit 20] [--json]
  stoker coordinator  [--config /etc/stoker/coordinator.toml]
  stoker agent        [--config /etc/stoker/agent.toml]
  stoker version

Environment:
  STOKER_COORDINATOR  Coordinator address (e.g. coordinator:7420 or https://coordinator.example.com)
  STOKER_TOKEN        Optional bearer token when coordinator uses auth.mode = "token"
  STOKER_TOKEN_FILE   Optional path to bearer token file
`)
}

type commonFlags struct {
	coordinator string
	token       string
	asJSON      bool
}

func newFlagSet(name string, stderr io.Writer) (*flag.FlagSet, *commonFlags) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	c := &commonFlags{}
	fs.StringVar(&c.coordinator, "coordinator", "", "coordinator address (or STOKER_COORDINATOR)")
	fs.StringVar(&c.coordinator, "c", "", "coordinator address (shorthand)")
	fs.StringVar(&c.token, "token", "", "optional bearer token (or STOKER_TOKEN)")
	fs.BoolVar(&c.asJSON, "json", false, "output raw JSON")
	return fs, c
}

func (c *commonFlags) client() (*CoordinatorClient, error) {
	cfg, err := LoadClientConfig()
	if err != nil {
		return nil, err
	}
	baseURL, err := ResolveCoordinatorURL(c.coordinator, cfg)
	if err != nil {
		return nil, err
	}
	tok, err := ResolveToken(c.token, cfg)
	if err != nil {
		return nil, err
	}
	return NewCoordinatorClient(baseURL, tok), nil
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error {
	for part := range strings.SplitSeq(v, ",") {
		if p := strings.TrimSpace(part); p != "" {
			*s = append(*s, p)
		}
	}
	return nil
}

func cmdDeploy(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs, common := newFlagSet("deploy", stderr)
	var (
		nodes  stringList
		rev    string
		dryRun bool
		force  bool
	)
	fs.Var(&nodes, "node", "target node(s), comma-separated or repeatable")
	fs.StringVar(&rev, "rev", "", "git branch, tag, or commit SHA (defaults to coordinator default_branch)")
	fs.BoolVar(&dryRun, "dry-run", false, "evaluate and show changes without building or activating")
	fs.BoolVar(&force, "force", false, "deploy even if target store path matches current system")
	if err := fs.Parse(args); err != nil {
		return err
	}
	nodes = append(nodes, fs.Args()...)

	client, err := common.client()
	if err != nil {
		return err
	}

	enc := json.NewEncoder(stdout)
	ok, err := client.Deploy(ctx, protocol.DeployRequest{
		Rev:    rev,
		Nodes:  nodes,
		DryRun: dryRun,
		Force:  force,
	}, func(ev protocol.Event) {
		if common.asJSON {
			_ = enc.Encode(ev)
			return
		}
		printEvent(stdout, ev)
	})
	if err != nil {
		return err
	}
	if !ok {
		return errSilentExit
	}
	return nil
}

func printEvent(w io.Writer, ev protocol.Event) {
	prefix := "[coordinator]"
	if ev.Node != "" {
		prefix = fmt.Sprintf("[%s]", ev.Node)
	}
	ts := ev.Timestamp.Local().Format("15:04:05")
	dur := ""
	if ev.DurationMS > 0 {
		dur = fmt.Sprintf(" (%.1fs)", float64(ev.DurationMS)/1000.0)
	}
	if ev.Error != "" {
		fmt.Fprintf(w, "%s %-14s %-8s ERROR: %s%s\n", ts, prefix, ev.Phase, ev.Error, dur)
		return
	}
	msg := ev.Msg
	if ev.Status != "" && ev.Status != "ok" && msg == "" {
		msg = ev.Status
	} else if ev.Status != "" && ev.Status != "ok" {
		msg = fmt.Sprintf("%s: %s", ev.Status, msg)
	}
	fmt.Fprintf(w, "%s %-14s %-8s %s%s\n", ts, prefix, ev.Phase, msg, dur)
}

func cmdDiff(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs, common := newFlagSet("diff", stderr)
	var (
		nodes stringList
		rev   string
	)
	fs.Var(&nodes, "node", "target node(s), comma-separated or repeatable")
	fs.StringVar(&rev, "rev", "", "git branch, tag, or commit SHA")
	if err := fs.Parse(args); err != nil {
		return err
	}
	nodes = append(nodes, fs.Args()...)

	client, err := common.client()
	if err != nil {
		return err
	}
	resp, err := client.Diff(ctx, protocol.DiffRequest{Rev: rev, Nodes: nodes})
	if err != nil {
		return err
	}
	if common.asJSON {
		return writePrettyJSON(stdout, resp)
	}

	fmt.Fprintf(stdout, "Revision: %s\n\n", resp.Rev)
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NODE\tPLATFORM\tSTATUS\tDETAILS")
	for _, n := range resp.Nodes {
		status := "unchanged"
		details := filepath.Base(n.TargetPath)
		switch {
		case n.Error != "":
			status = "error"
			details = n.Error
		case n.Changed:
			status = "changed"
			if n.Diff != nil && n.Diff.Summary != "" {
				details = n.Diff.Summary
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", n.Node, n.Platform, status, details)
	}
	return tw.Flush()
}

func cmdStatus(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs, common := newFlagSet("status", stderr)
	if err := fs.Parse(args); err != nil {
		return err
	}

	client, err := common.client()
	if err != nil {
		return err
	}
	resp, err := client.Status(ctx)
	if err != nil {
		return err
	}
	if common.asJSON {
		return writePrettyJSON(stdout, resp)
	}

	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NODE\tSYSTEM\tROLE\tHEALTH\tREV\tLAST DEPLOY\tSYSTEM PATH")
	for _, n := range resp.Nodes {
		health := "ok"
		if !n.Reachable {
			health = "unreachable"
		} else if n.Pending != nil {
			health = string(n.Pending.Status)
		}
		rev := n.LastRev
		if len(rev) > 10 {
			rev = rev[:10]
		}
		if rev == "" {
			rev = "-"
		}
		lastDeploy := "-"
		if n.LastDeployAt != nil {
			lastDeploy = n.LastDeployAt.Local().Format("2006-01-02 15:04")
		}
		sysPath := "-"
		if n.CurrentSystem != "" {
			sysPath = filepath.Base(n.CurrentSystem)
		} else if n.Error != "" {
			sysPath = n.Error
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", n.Node, n.System, n.Role, health, rev, lastDeploy, sysPath)
	}
	return tw.Flush()
}

func cmdRollback(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs, common := newFlagSet("rollback", stderr)
	if err := fs.Parse(args); err != nil {
		return err
	}
	nodes := fs.Args()
	if len(nodes) == 0 {
		return errors.New("rollback requires at least one node name")
	}

	client, err := common.client()
	if err != nil {
		return err
	}
	resp, err := client.Rollback(ctx, nodes)
	if err != nil {
		return err
	}

	anyErr := false
	for _, r := range resp.Results {
		if r.Error != "" {
			anyErr = true
		}
	}
	if common.asJSON {
		if err := writePrettyJSON(stdout, resp); err != nil {
			return err
		}
	} else {
		for _, r := range resp.Results {
			if r.Error != "" {
				fmt.Fprintf(stdout, "%-16s FAILED: %s\n", r.Node, r.Error)
			} else {
				fmt.Fprintf(stdout, "%-16s %s -> %s\n", r.Node, r.Status, filepath.Base(r.PreviousPath))
			}
		}
	}
	if anyErr {
		return errSilentExit
	}
	return nil
}

func cmdHistory(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs, common := newFlagSet("history", stderr)
	var (
		node  string
		limit int
	)
	fs.StringVar(&node, "node", "", "filter history by node name")
	fs.IntVar(&limit, "limit", 20, "maximum entries to show")
	if err := fs.Parse(args); err != nil {
		return err
	}

	client, err := common.client()
	if err != nil {
		return err
	}
	entries, err := client.History(ctx, node, limit)
	if err != nil {
		return err
	}
	if common.asJSON {
		return writePrettyJSON(stdout, entries)
	}

	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TIME\tNODE\tREV\tSTATUS\tDURATION\tSUMMARY")
	for _, e := range entries {
		rev := e.Rev
		if len(rev) > 10 {
			rev = rev[:10]
		}
		summary := e.Error
		if summary == "" && e.Diff != nil {
			summary = e.Diff.Summary
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%.1fs\t%s\n",
			e.Timestamp.Local().Format("2006-01-02 15:04:05"),
			e.Node,
			rev,
			e.Status,
			float64(e.DurationMS)/1000.0,
			summary,
		)
	}
	return tw.Flush()
}

func cmdCoordinator(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("coordinator", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "/etc/stoker/coordinator.toml", "path to coordinator config")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.LoadCoordinatorConfig(*cfgPath)
	if err != nil {
		return err
	}
	srv, err := coordinator.NewServer(cfg, coordinator.ServerOptions{})
	if err != nil {
		return err
	}
	return serveHTTP(ctx, "coordinator", cfg.ListenAddr, cfg.ListenPort, srv.Handler(), stderr)
}

func cmdAgent(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "/etc/stoker/agent.toml", "path to agent config")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.LoadAgentConfig(*cfgPath)
	if err != nil {
		return err
	}
	srv, err := agent.NewServer(cfg, agent.ServerOptions{})
	if err != nil {
		return err
	}
	return serveHTTP(ctx, "agent", cfg.ListenAddr, cfg.ListenPort, srv.Handler(), stderr)
}

func cmdActivateWorker(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("activate-worker", flag.ContinueOnError)
	fs.SetOutput(stderr)
	stateDir := fs.String("state-dir", "/run/stoker", "ephemeral state directory")
	persistDir := fs.String("persist-dir", "/var/lib/stoker", "persistent state directory")
	platName := fs.String("platform", "nixos", "platform (nixos or darwin)")
	timeoutStr := fs.String("activation-timeout", "240s", "activation timeout")
	selfBin := fs.String("self-bin", "", "path to stoker binary")
	if err := fs.Parse(args); err != nil {
		return err
	}
	timeout, err := time.ParseDuration(*timeoutStr)
	if err != nil {
		return fmt.Errorf("invalid activation-timeout: %w", err)
	}
	bin := *selfBin
	if bin == "" {
		bin, err = os.Executable()
		if err != nil {
			return err
		}
	}
	plat, err := agent.NewPlatform(*platName)
	if err != nil {
		return err
	}
	state := agent.NewStateStore(*stateDir, *persistDir)
	return agent.RunActivate(ctx, state, plat, nix.NewCLIRunner(), bin, timeout, stderr)
}

func cmdWatchdog(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("watchdog", flag.ContinueOnError)
	fs.SetOutput(stderr)
	stateDir := fs.String("state-dir", "/run/stoker", "ephemeral state directory")
	persistDir := fs.String("persist-dir", "/var/lib/stoker", "persistent state directory")
	platName := fs.String("platform", "nixos", "platform (nixos or darwin)")
	deployID := fs.String("deploy-id", "", "deploy ID to watch")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *deployID == "" {
		return errors.New("--deploy-id is required")
	}
	plat, err := agent.NewPlatform(*platName)
	if err != nil {
		return err
	}
	state := agent.NewStateStore(*stateDir, *persistDir)
	return agent.RunWatchdog(ctx, state, plat, *deployID, 500*time.Millisecond, stderr)
}

func serveHTTP(ctx context.Context, role, listenAddr string, port int, handler http.Handler, logOut io.Writer) error {
	logger := log.New(logOut, fmt.Sprintf("[stoker-%s] ", role), log.LstdFlags)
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
