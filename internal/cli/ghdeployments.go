package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

const (
	ghDescriptionMax = 140              // GitHub's limit for a status description
	ghDrainTimeout   = 15 * time.Second // how long a finished deploy waits for GitHub
)

// ghDeployments mirrors changed hosts to GitHub's Deployments API, one environment per host.
type ghDeployments struct {
	api, token, ref, logURL string

	stderr  io.Writer
	http    *http.Client
	cancel  context.CancelFunc
	updates chan ghUpdate // sent from its own goroutine, so GitHub never holds up a deploy
	done    chan error    // the first error, once every update is sent
}

type ghUpdate struct{ node, state, description string }

type ghCreateRequest struct {
	Ref              string   `json:"ref"`
	Environment      string   `json:"environment"`
	Description      string   `json:"description"`
	AutoMerge        bool     `json:"auto_merge"`
	RequiredContexts []string `json:"required_contexts"` // empty, or GitHub waits on the workflow that is deploying
}

type ghCreateResponse struct {
	ID int64 `json:"id"`
}

type ghStatusRequest struct {
	State       string `json:"state"`
	Description string `json:"description"`
	LogURL      string `json:"log_url,omitempty"`
}

// newGHDeployments reads the repository, token and run from the Actions environment.
func newGHDeployments(ctx context.Context, stderr io.Writer, rev string) (*ghDeployments, error) {
	repo, token := os.Getenv("GITHUB_REPOSITORY"), os.Getenv("GITHUB_TOKEN")
	if repo == "" || token == "" || rev == "" {
		return nil, errors.New("needs --rev, GITHUB_REPOSITORY and GITHUB_TOKEN")
	}
	// A canceled deploy still has to close what it opened.
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	g := &ghDeployments{
		api:     cmp.Or(os.Getenv("GITHUB_API_URL"), "https://api.github.com") + "/repos/" + repo + "/deployments",
		token:   token,
		ref:     rev,
		stderr:  stderr,
		http:    &http.Client{Timeout: 10 * time.Second},
		cancel:  cancel,
		updates: make(chan ghUpdate, 256),
		done:    make(chan error, 1),
	}
	if run := os.Getenv("GITHUB_RUN_ID"); run != "" {
		g.logURL = cmp.Or(os.Getenv("GITHUB_SERVER_URL"), "https://github.com") + "/" + repo + "/actions/runs/" + run
	}
	go func() { g.done <- g.send(ctx) }()
	return g, nil
}

func (g *ghDeployments) HandleEvent(ev protocol.Event) {
	if up, ok := ghUpdateFor(ev); ok {
		g.updates <- up
	}
}

// Close waits for GitHub and warns if it refused anything.
func (g *ghDeployments) Close(error) {
	close(g.updates)
	defer time.AfterFunc(ghDrainTimeout, g.cancel).Stop()
	if err := <-g.done; err != nil {
		warnGHDeployments(g.stderr, err)
	}
	g.cancel()
}

// ghUpdateFor maps an event to a deployment status; most events have none.
func ghUpdateFor(ev protocol.Event) (ghUpdate, bool) {
	switch {
	case ev.Node == "":
		return ghUpdate{}, false
	case ev.Status == protocol.StatusChanged:
		return ghUpdate{ev.Node, "in_progress", "building"}, true
	case ev.Phase == protocol.PhaseEval:
		return ghUpdate{}, false // unchanged, offline, or never evaluated
	case ev.Error != "":
		return ghUpdate{ev.Node, "failure", cleanError(ev.Error)}, true
	case ev.Status == "skipped":
		return ghUpdate{ev.Node, "inactive", "unchanged"}, true
	case ev.Phase == protocol.PhaseActivate:
		return ghUpdate{ev.Node, "in_progress", "activating"}, true
	case ev.Phase == protocol.PhaseConfirm && ev.Status == "ok":
		took := formatClock(time.Duration(ev.DurationMS) * time.Millisecond)
		return ghUpdate{ev.Node, "success", strings.TrimSpace("deployed in " + took + " " + ansi.Strip(formatDiffCounts(ev.Diff)))}, true
	}
	return ghUpdate{}, false
}

// send posts updates until the channel closes, then marks hosts that never finished.
func (g *ghDeployments) send(ctx context.Context) error {
	var firstErr error
	open := map[string]int64{}
	post := func(up ghUpdate) {
		if err := g.post(ctx, open, up); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for up := range g.updates {
		post(up)
	}
	for node := range open {
		post(ghUpdate{node, "error", "deploy ended before this host finished"})
	}
	return firstErr
}

// post sets a host's status, creating its deployment on the first one.
func (g *ghDeployments) post(ctx context.Context, open map[string]int64, up ghUpdate) error {
	id, ok := open[up.node]
	if !ok {
		if up.state == "inactive" {
			return nil // a direct deploy built it and found nothing changed
		}
		created, err := protocol.DoHTTPJSON[ghCreateResponse](ctx, g.http, "github", http.MethodPost, g.api, g.token, ghCreateRequest{
			Ref: g.ref, Environment: up.node, Description: "stoker deploy", RequiredContexts: []string{},
		})
		if err != nil {
			return err
		}
		id = created.ID
		open[up.node] = id
	}
	if up.state != "in_progress" {
		delete(open, up.node)
	}
	line, _, _ := strings.Cut(ansi.Strip(up.description), "\n")
	resp, err := protocol.DoHTTP(ctx, g.http, "github", http.MethodPost, fmt.Sprintf("%s/%d/statuses", g.api, id), g.token, ghStatusRequest{
		State: up.state, Description: ansi.Truncate(line, ghDescriptionMax, "…"), LogURL: g.logURL,
	})
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func warnGHDeployments(w io.Writer, err error) {
	if isGitHubActions() {
		_, _ = fmt.Fprintf(w, "::warning title=stoker: github deployments::%s\n", ghaEscape(err.Error()))
		return
	}
	_, _ = fmt.Fprintf(termWriter(w), "%s github deployments: %v\n", styleWarn.Render("warning:"), err)
}
