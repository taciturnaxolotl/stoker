package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"tangled.org/dunkirk.sh/stoker/internal/nix"
	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

// ANSI 0-15 only, so the terminal theme picks the exact shades.
var (
	styleOK     = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	styleErr    = lipgloss.NewStyle().Foreground(lipgloss.Color("1")).Bold(true)
	styleErrDim = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	styleWarn   = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	styleAccent = lipgloss.NewStyle().Foreground(lipgloss.Color("6")).Bold(true)
	styleDim    = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	styleNode   = lipgloss.NewStyle().Foreground(lipgloss.Color("5")).Bold(true)
	stylePhase  = lipgloss.NewStyle().Foreground(lipgloss.Color("4"))
	styleBold   = lipgloss.NewStyle().Bold(true)
)

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func termWriter(w io.Writer) io.Writer {
	cw := colorprofile.NewWriter(w, os.Environ())
	// CI log viewers (GitHub Actions, Forgejo, Woodpecker) render ANSI even though stdout is a pipe.
	if cw.Profile < colorprofile.ANSI && isCI() && os.Getenv("NO_COLOR") == "" {
		cw.Profile = colorprofile.ANSI
	}
	return cw
}

func isCI() bool {
	return os.Getenv("CI") != "" || os.Getenv("GITHUB_ACTIONS") == "true"
}

func isGitHubActions() bool { return os.Getenv("GITHUB_ACTIONS") == "true" }

func isTTY(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(f.Fd())
}

func termSize(w io.Writer) (int, int, error) {
	f, ok := w.(*os.File)
	if !ok {
		return 0, 0, os.ErrInvalid
	}
	return term.GetSize(f.Fd())
}

func terminalWidth(w io.Writer) int {
	f, ok := w.(*os.File)
	if !ok {
		return 0
	}
	width, _, err := term.GetSize(f.Fd())
	if err != nil || width <= 0 {
		return 0
	}
	return width
}

const (
	ansiHideCursor = "\x1b[?25l"
	ansiShowCursor = "\x1b[?25h"
	ansiSyncStart  = "\x1b[?2026h"
	ansiSyncEnd    = "\x1b[?2026l"
)

// withSpinner runs fn while showing a subtle inline spinner on TTY stderr.
func withSpinner[T any](stderr io.Writer, enabled bool, label string, fn func() (T, error)) (T, error) {
	if !enabled || !isTTY(stderr) {
		return fn()
	}

	tw := termWriter(stderr)
	_, _ = fmt.Fprint(tw, ansiHideCursor)
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		start := time.Now()
		ticker := time.NewTicker(80 * time.Millisecond)
		defer ticker.Stop()
		i := 0
		for {
			elapsed := time.Since(start)
			suffix := ""
			if elapsed >= time.Second {
				suffix = styleDim.Render(fmt.Sprintf(" %.1fs", elapsed.Seconds()))
			}
			_, _ = fmt.Fprintf(tw, "%s\r\x1b[2K%s %s%s%s", ansiSyncStart, styleAccent.Render(spinnerFrames[i%len(spinnerFrames)]), styleDim.Render(label), suffix, ansiSyncEnd)
			i++
			select {
			case <-done:
				_, _ = fmt.Fprintf(tw, "\r\x1b[2K%s", ansiShowCursor)
				return
			case <-ticker.C:
			}
		}
	})

	res, err := fn()
	close(done)
	wg.Wait()
	return res, err
}

// deployUI streams log lines into normal terminal scrollback above a live,
// nom-style frame (┏━ ┃ ┣━ ┗━ ∑) with one section per node. When stdout is
// not a TTY (CI), the frame is replaced by append-only lines: phase changes,
// one line per finished build, a heartbeat for long builds, and the same final
// dix block, folded into collapsible groups on GitHub Actions.
type deployUI struct {
	rawOut io.Writer
	out    io.Writer
	tty    bool

	mu          sync.Mutex
	startedAt   time.Time
	order       []string
	nodes       map[string]*nodeProgress
	fetchMsg    string
	hasLogs     bool
	footerLines int
	frame       int
	rev         string
	stopCh      chan struct{}
	stoppedCh   chan struct{}
}

type nodeProgress struct {
	name       string
	phase      protocol.EventPhase
	status     string
	buildStats *protocol.BuildStats
	diff       *protocol.ClosureDiff
	active     []protocol.ActiveBuild
	activeAt   time.Time
	graph      *protocol.BuildGraph
	drvs       map[string]protocol.ActiveBuild
	durationMS int64
	startedAt  time.Time
	finished   bool
	lastLog    string

	// Plain (non-TTY) mode bookkeeping.
	printedPhase protocol.EventPhase
	reported     map[string]bool
	lastPrintAt  time.Time
}

func newDeployUI(rawOut io.Writer) *deployUI {
	ui := &deployUI{
		rawOut:    rawOut,
		out:       termWriter(rawOut),
		tty:       isTTY(rawOut),
		startedAt: time.Now(),
		nodes:     make(map[string]*nodeProgress),
	}
	if ui.tty {
		_, _ = fmt.Fprint(ui.out, ansiHideCursor)
	}
	ui.stopCh = make(chan struct{})
	ui.stoppedCh = make(chan struct{})
	go ui.tickLoop()
	return ui
}

// plainHeartbeat is how long a building node may stay silent in CI logs before
// we print what it is still working on.
const plainHeartbeat = 30 * time.Second

func (u *deployUI) tickLoop() {
	defer close(u.stoppedCh)
	interval := 90 * time.Millisecond
	if !u.tty {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-u.stopCh:
			u.mu.Lock()
			u.renderFrameLocked(nil, true)
			u.mu.Unlock()
			return
		case <-ticker.C:
			u.mu.Lock()
			u.frame++
			if u.tty {
				u.renderFrameLocked(nil, false)
			} else {
				u.renderFrameLocked(u.heartbeatLinesLocked(), false)
			}
			u.mu.Unlock()
		}
	}
}

func (u *deployUI) Close() {
	if u.stopCh == nil {
		return
	}
	close(u.stopCh)
	<-u.stoppedCh
}

// heartbeatLinesLocked lists still-running builds for nodes that have been
// quiet in plain mode, so long builds don't look hung in CI.
func (u *deployUI) heartbeatLinesLocked() []string {
	var lines []string
	for _, name := range u.order {
		np := u.nodes[name]
		if np.finished || np.phase != protocol.PhaseBuild || time.Since(np.lastPrintAt) < plainHeartbeat {
			continue
		}
		since := time.Since(np.activeAt)
		var running []string
		for _, a := range np.active {
			if a.Status == "" && a.Kind == "build" {
				running = append(running, formatActivity(a, time.Duration(a.ElapsedMS)*time.Millisecond+since))
			}
		}
		if len(running) == 0 {
			continue
		}
		np.lastPrintAt = time.Now()
		for _, r := range running {
			lines = append(lines, styleNode.Render(name)+" "+r)
		}
	}
	return lines
}

// isProgressLine reports tracker lines that only narrate what the live frame already shows.
// isLegacyProgress matches the "↑ 1/17  building foo" lines older agents send.
func isLegacyProgress(msg string) bool {
	return strings.HasPrefix(msg, "↑ ") || strings.HasPrefix(msg, "↓ ")
}

func isProgressLine(msg string) bool {
	if stats, rest, legacy := strings.Cut(msg, "  "); legacy && (strings.HasPrefix(stats, "↑ ") || strings.HasPrefix(stats, "↓ ")) {
		msg = rest
	} else if strings.HasPrefix(msg, "↑ ") || strings.HasPrefix(msg, "↓ ") {
		return true
	}
	return msg == "" ||
		strings.HasPrefix(msg, "building ") ||
		strings.HasPrefix(msg, "fetching ") ||
		strings.HasPrefix(msg, "uploading ")
}

func (u *deployUI) HandleEvent(ev protocol.Event) {
	u.mu.Lock()
	defer u.mu.Unlock()

	var scrollLines []string
	width := terminalWidth(u.rawOut)

	if ev.Node == "" {
		switch ev.Phase {
		case protocol.PhaseFetch:
			if ev.Status == "ok" {
				u.fetchMsg = ""
				rev := strings.TrimPrefix(ev.Msg, "resolved commit ")
				u.rev = rev
				line := fmt.Sprintf("%s %s %s", styleOK.Render(">"), "Deploying", styleAccent.Render(rev))
				scrollLines = append(scrollLines, wrapLines(line, width, "  ")...)
			} else {
				u.fetchMsg = ev.Msg
				if !u.tty && ev.Msg != "" {
					scrollLines = append(scrollLines, styleDim.Render(ev.Msg))
				}
			}
		case protocol.PhaseDone:
			u.fetchMsg = ""
			if ev.Error != "" {
				scrollLines = append(scrollLines, wrapLines(styleErr.Render("ERROR ")+cleanError(ev.Error), width, "  ")...)
			} else if len(u.order) == 0 {
				if ev.Status == "ok" {
					scrollLines = append(scrollLines, styleOK.Render("> ")+firstNonEmpty(ev.Msg, "deploy complete"))
				} else {
					scrollLines = append(scrollLines, styleErr.Render("ERROR ")+firstNonEmpty(ev.Msg, "deploy failed"))
				}
			}
		}
		u.renderFrameLocked(scrollLines, false)
		return
	}

	np, ok := u.nodes[ev.Node]
	if !ok {
		np = &nodeProgress{name: ev.Node, startedAt: time.Now()}
		u.nodes[ev.Node] = np
		u.order = append(u.order, ev.Node)
	}

	var plainLines []string
	if !u.tty {
		plainLines = u.plainTransitionsLocked(np, ev)
	}

	np.phase = ev.Phase
	if ev.DurationMS > 0 {
		np.durationMS = ev.DurationMS
	}
	if ev.Active != nil {
		np.active = *ev.Active
		np.activeAt = time.Now()
		np.noteDrvStates(np.active)
	}
	if ev.Graph != nil {
		np.graph = ev.Graph
	}
	if ev.BuildStats != nil {
		np.buildStats = ev.BuildStats
	}
	if ev.Diff != nil {
		np.diff = ev.Diff
	}
	if ev.Phase != protocol.PhaseBuild || ev.Status != "" || ev.Error != "" {
		np.active = nil
		np.buildStats = nil
	}

	emitScroll := func(body string) {
		if body == "" || body == np.lastLog {
			return
		}
		np.lastLog = body
		prefix := styleNode.Render(ev.Node) + " "
		for i, l := range strings.Split(body, "\n") {
			if i > 0 {
				prefix = styleDim.Render(ev.Node+">") + " "
			}
			scrollLines = append(scrollLines, wrapLines(prefix+l, width, "  ")...)
		}
	}

	if ev.Error != "" {
		np.status = firstNonEmpty(ev.Status, "failed")
		np.finished = true
		emitScroll(styleErrDim.Render(cleanError(ev.Error)))
	} else {
		switch ev.Status {
		case "skipped":
			np.status = "skipped"
			np.finished = true
		case "dry_run":
			np.status = "dry_run"
			np.finished = true
			emitScroll(styleWarn.Render(cleanBuildSummary(ev.Msg)))
		case "failed", "rolled_back":
			np.status = ev.Status
			np.finished = true
			emitScroll(styleErrDim.Render(firstNonEmpty(ev.Msg, ev.Status)))
		case "ok":
			if ev.Phase == protocol.PhaseConfirm {
				np.status = "ok"
				np.finished = true
			} else if ev.Msg != "" {
				emitScroll(formatBuildSummary(ev.Msg))
			}
		default:
			switch {
			case ev.Phase == protocol.PhaseBuild:
				if (ev.Active != nil || isLegacyProgress(ev.Msg)) && isProgressLine(ev.Msg) {
					break
				}
				if formatted, ok := formatLogBody(ev.Msg); ok {
					emitScroll(formatted)
				}
			case ev.Phase == protocol.PhaseActivate && ev.Msg != "" && u.tty:
				emitScroll(stylePhase.Render("activating"))
			case ev.Phase == protocol.PhaseRoute && ev.Msg != "" && !strings.Contains(ev.Msg, "(builder role)"):
				emitScroll(ev.Msg)
			}
		}
	}

	if !u.tty {
		scrollLines = append(plainLines, scrollLines...)
		if np.finished && np.printedPhase != "finished" {
			np.printedPhase = "finished"
			scrollLines = append(scrollLines, styleNode.Render(np.name)+" "+nodeResult(np))
		}
		if len(scrollLines) > 0 {
			np.lastPrintAt = time.Now()
		}
	}
	u.renderFrameLocked(scrollLines, false)
}

// plainTransitionsLocked derives append-only CI lines from an event before it
// is applied: a line per phase change and one per newly finished or failed build.
func (u *deployUI) plainTransitionsLocked(np *nodeProgress, ev protocol.Event) []string {
	var lines []string
	prefix := styleNode.Render(np.name) + " "
	if ev.Phase != np.printedPhase && np.printedPhase != "finished" && ev.Error == "" && ev.Status == "" {
		np.printedPhase = ev.Phase
		line := prefix + styleOK.Render(">") + " " + stylePhase.Render(string(ev.Phase))
		if ev.Msg != "" && ev.Active == nil && ev.Phase != protocol.PhaseBuild {
			line += " " + styleDim.Render(cleanBuildSummary(ev.Msg))
		}
		lines = append(lines, line)
	}
	if ev.Active != nil {
		if np.reported == nil {
			np.reported = map[string]bool{}
		}
		for _, a := range *ev.Active {
			key := a.Kind + "\x00" + a.Name + "\x00" + a.Status
			if a.Status == "" || np.reported[key] {
				continue
			}
			np.reported[key] = true
			// Individual downloads are too chatty for CI; their totals land on the build summary.
			if a.Kind != "build" && a.Status == "done" {
				continue
			}
			lines = append(lines, prefix+formatActivity(a, time.Duration(a.ElapsedMS)*time.Millisecond))
		}
	}
	return lines
}

func (u *deployUI) renderFrameLocked(scrollLines []string, final bool) {
	if !u.tty {
		u.renderPlainLocked(scrollLines, final)
		return
	}
	width := terminalWidth(u.rawOut)
	if len(scrollLines) > 0 {
		u.hasLogs = true
	}

	var footer []string
	if u.fetchMsg != "" && len(u.order) == 0 {
		line := fmt.Sprintf("%s %s", styleAccent.Render(spinnerFrames[u.frame%len(spinnerFrames)]), styleDim.Render(u.fetchMsg))
		footer = append(footer, fitSingleLine(line, width))
	}
	if len(u.order) > 0 {
		if u.hasLogs {
			footer = append(footer, "")
		}
		if final {
			footer = append(footer, u.formatFinalLocked(width)...)
		} else {
			footer = append(footer, u.formatLiveFrameLocked(width)...)
		}
	}

	var buf strings.Builder
	buf.WriteString(ansiSyncStart)
	if u.footerLines > 0 {
		if u.footerLines > 1 {
			fmt.Fprintf(&buf, "\x1b[%dA", u.footerLines-1)
		}
		buf.WriteString("\r\x1b[J")
	}
	for _, line := range scrollLines {
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	for i, line := range footer {
		buf.WriteString(line)
		if i < len(footer)-1 {
			buf.WriteByte('\n')
		}
	}
	if final {
		if len(footer) > 0 {
			buf.WriteByte('\n')
		}
		buf.WriteString(ansiShowCursor)
	}
	buf.WriteString(ansiSyncEnd)

	_, _ = io.WriteString(u.out, buf.String())
	u.footerLines = len(footer)
}

// renderPlainLocked appends lines for non-TTY output; the final call prints
// the per-host results, folded into ::group:: sections on GitHub Actions, and
// writes a Markdown job summary when $GITHUB_STEP_SUMMARY is set.
func (u *deployUI) renderPlainLocked(lines []string, final bool) {
	var buf strings.Builder
	for _, l := range lines {
		buf.WriteString(l)
		buf.WriteByte('\n')
	}
	if final && len(u.order) > 0 {
		gha := isGitHubActions()
		buf.WriteByte('\n')
		prevDiff := false
		for _, sec := range u.finalSectionsLocked() {
			switch {
			case sec.diff != nil && gha:
				// Group titles are plain text in the Actions log viewer.
				buf.WriteString("::group::" + ansi.Strip(sec.header) + "\n")
				for _, l := range formatDiffLines(sec.diff, 0, "") {
					buf.WriteString(l + "\n")
				}
				buf.WriteString("::endgroup::\n")
			case sec.diff != nil:
				if !prevDiff {
					buf.WriteByte('\n')
				}
				buf.WriteString(sec.header + "\n")
				for _, l := range formatDiffLines(sec.diff, 0, "") {
					buf.WriteString(l + "\n")
				}
				buf.WriteByte('\n')
			default:
				buf.WriteString(sec.header + "\n")
			}
			prevDiff = sec.diff != nil && !gha
		}
		for _, name := range u.order {
			np := u.nodes[name]
			if gha && np.finished && np.status != "ok" && np.status != "skipped" && np.status != "dry_run" {
				fmt.Fprintf(&buf, "::error title=stoker: %s %s::%s\n", name, firstNonEmpty(np.status, "failed"), ghaEscape(ansi.Strip(np.lastLog)))
			}
		}
		if summary := u.formatFinalSummaryLocked(); summary != "" {
			if !prevDiff {
				buf.WriteByte('\n')
			}
			buf.WriteString(summary + "\n")
		}
		u.writeStepSummaryLocked()
	}
	_, _ = io.WriteString(u.out, buf.String())
}

func ghaEscape(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(s)
}

// writeStepSummaryLocked appends a Markdown deploy report to the GitHub job summary page.
func (u *deployUI) writeStepSummaryLocked() {
	path := os.Getenv("GITHUB_STEP_SUMMARY")
	if path == "" {
		return
	}
	var b strings.Builder
	b.WriteString("### stoker deploy")
	if u.rev != "" {
		fmt.Fprintf(&b, " `%s`", u.rev)
	}
	b.WriteString("\n\n| host | result | time | changes |\n|---|---|---|---|\n")
	for _, name := range u.order {
		np := u.nodes[name]
		result, dur := ansi.Strip(nodeState(np)), nodeDuration(np)
		changes := ansi.Strip(formatDiffCounts(np.diff))
		fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", name, result, dur, changes)
	}
	for _, name := range u.order {
		np := u.nodes[name]
		if np.status != "ok" || np.diff == nil {
			continue
		}
		lines := formatDiffLines(np.diff, 0, "")
		if len(lines) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n<details><summary><b>%s</b> %s</summary>\n\n```\n", name, ansi.Strip(formatDiffCounts(np.diff)))
		for _, l := range lines {
			b.WriteString(ansi.Strip(l) + "\n")
		}
		b.WriteString("```\n\n</details>\n")
	}
	if summary := u.formatFinalSummaryLocked(); summary != "" {
		b.WriteString("\n" + ansi.Strip(summary) + "\n")
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(b.String())
}

// nom frame glyphs and colors (nix-output-monitor lib/NOM/Print.hs).
const (
	glyphRunning = "⏵"
	glyphDone    = "✔"
	glyphPlanned = "⏸"
	glyphWarn    = "⚠"
	glyphDown    = "↓"
	glyphUp      = "↑"
	glyphClock   = "⏱"
)

var (
	frameStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("4"))
	styleRunning = lipgloss.NewStyle().Foreground(lipgloss.Color("3")).Bold(true)
	stylePlanned = lipgloss.NewStyle().Foreground(lipgloss.Color("4"))
	styleHost    = lipgloss.NewStyle().Foreground(lipgloss.Color("5"))
)

// formatLiveFrameLocked renders the in-progress deploy as a nom-style frame:
//
//	┏━ ⠋ beef  build  ⏱ 41s
//	┃  ⏵ stoker-9f65a6d (buildPhase) ⏱ 12s
//	┃  ↓ ⏵ foo-1.2 from cache.nixos.org 1.2 MiB/3.4 MiB ⏱ 2s
//	┣━ ✔ prattle  done  ⏱ 19.2s
//	┗━ ⏵ 1 ✔ 3 ⏸ 5 ↓ ⏵ 1 ↓ ✔ 4 ⏱ 1m02s
func (u *deployUI) formatLiveFrameLocked(width int) []string {
	maxRows := 6
	if _, h, err := termSize(u.rawOut); err == nil && h > 0 {
		maxRows = max(3, h/3/max(1, u.activeNodeCountLocked()))
	}

	var lines []string
	var total protocol.BuildStats
	multi := len(u.order) > 1
	headers := u.formatNodeHeaders(multi)
	for i, name := range u.order {
		np := u.nodes[name]
		corner := "┣━"
		if i == 0 {
			corner = "┏━"
		}
		lines = append(lines, fitSingleLine(frameStyle.Render(corner)+" "+headers[name], width))
		if !np.finished {
			for _, row := range u.formatActivityRows(np, maxRows, len(u.order) == 1) {
				lines = append(lines, fitSingleLine(frameStyle.Render("┃")+"  "+row, width))
			}
		}
		if s := np.buildStats; s != nil && !np.finished {
			total.Running += s.Running
			total.Done += s.Done
			total.Expected += s.Expected
			total.Failed += s.Failed
			total.FetchRunning += s.FetchRunning
			total.FetchDone += s.FetchDone
			total.FetchExpected += s.FetchExpected
		}
	}

	// One host: its build counters live on the closing line. Several hosts:
	// each header already has its counters, so close with a per-host tally.
	var tally string
	if multi {
		tally = strings.Join(u.hostTallyLocked(), styleDim.Render(", "))
	} else {
		tally = strings.Join(statCells(&total), " ")
	}
	if tally != "" {
		tally += " "
	}
	tally += styleDim.Render(glyphClock + " " + formatClock(time.Since(u.startedAt)))
	lines = append(lines, fitSingleLine(frameStyle.Render("┗━")+" "+tally, width))
	return lines
}

// hostTallyLocked counts hosts by phase or outcome, e.g. "2 building", "1 deployed".
func (u *deployUI) hostTallyLocked() []string {
	type bucket struct {
		label string
		style lipgloss.Style
		n     int
	}
	var buckets []*bucket
	index := map[string]*bucket{}
	for _, name := range u.order {
		np := u.nodes[name]
		label, st := string(np.phase), stylePhase
		if np.phase == protocol.PhaseBuild {
			label = "building"
		}
		if np.finished {
			label = ansi.Strip(nodeState(np))
			st = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
			switch np.status {
			case "ok":
				st = styleOK
			case "skipped":
			case "dry_run":
				st = styleWarn
			default:
				st = styleErr
			}
		}
		b := index[label]
		if b == nil {
			b = &bucket{label: label, style: st}
			index[label] = b
			buckets = append(buckets, b)
		}
		b.n++
	}
	cells := make([]string, len(buckets))
	for i, b := range buckets {
		cells[i] = b.style.Render(fmt.Sprintf("%d %s", b.n, b.label))
	}
	return cells
}

func (u *deployUI) activeNodeCountLocked() int {
	n := 0
	for _, name := range u.order {
		if np := u.nodes[name]; !np.finished && len(np.active) > 0 {
			n++
		}
	}
	return n
}

// nodeHeaderCols splits a node's live header into icon, state word, elapsed
// clock, and trailing detail (build counters or diff counts) so the frame can
// align every column across hosts.
func (u *deployUI) nodeHeaderCols(np *nodeProgress, withStats bool) (icon, state, clock, detail string) {
	switch {
	case !np.finished:
		icon = styleAccent.Render(spinnerFrames[u.frame%len(spinnerFrames)])
		state = stylePhase.Render(string(np.phase))
		if withStats && np.buildStats != nil {
			detail = strings.Join(statCells(np.buildStats), " ")
		}
	case np.status == "ok":
		icon = styleOK.Render(glyphDone)
		state = styleOK.Render("done")
		detail = formatDiffCounts(np.diff)
	case np.status == "skipped":
		icon = styleDim.Render("·")
		state = styleDim.Render("unchanged")
	case np.status == "dry_run":
		icon = styleWarn.Render("○")
		state = styleWarn.Render("dry-run")
	default:
		icon = styleErr.Render(glyphWarn)
		state = styleErr.Render(np.status)
	}
	elapsed := time.Duration(np.durationMS) * time.Millisecond
	if np.durationMS == 0 {
		elapsed = time.Since(np.startedAt)
	}
	return icon, state, formatClock(elapsed), detail
}

// formatNodeHeaders renders live headers with the name column aligned and
// everything after it flowing naturally.
func (u *deployUI) formatNodeHeaders(withStats bool) map[string]string {
	nameW := 0
	for _, name := range u.order {
		nameW = max(nameW, len(name))
	}
	out := make(map[string]string, len(u.order))
	for _, name := range u.order {
		icon, state, clock, detail := u.nodeHeaderCols(u.nodes[name], withStats)
		line := fmt.Sprintf("%s %s %s %s", icon, styleBold.Render(fmt.Sprintf("%-*s", nameW, name)), state, styleDim.Render(glyphClock+" "+clock))
		if detail != "" {
			line += " " + detail
		}
		out[name] = line
	}
	return out
}

// formatActivityRows renders running builds and transfers, then recently
// finished ones, nom-style, capped at maxRows.
func (u *deployUI) formatActivityRows(np *nodeProgress, maxRows int, alone bool) []string {
	since := time.Since(np.activeAt)
	var rows []string
	shown := 0
	active := np.active
	if np.graph != nil && len(np.graph.Nodes) > 0 && np.phase == protocol.PhaseBuild {
		// The graph replaces the flat build list; transfers still get their own rows.
		graphRows := maxRows
		if alone {
			graphRows = max(maxRows, 12)
		}
		rows = formatGraphRows(np, graphRows, time.Now())
		active = slices.DeleteFunc(slices.Clone(active), func(a protocol.ActiveBuild) bool { return a.Kind == "build" })
		maxRows = max(2, maxRows/3)
	}
	for _, a := range active {
		if shown >= maxRows {
			break
		}
		if a.Status != "" && shown >= maxRows-1 {
			continue
		}
		elapsed := time.Duration(a.ElapsedMS) * time.Millisecond
		if a.Status == "" {
			elapsed += since
		}
		rows = append(rows, formatActivity(a, elapsed))
		shown++
	}
	running := 0
	for _, a := range active {
		if a.Status == "" {
			running++
		}
	}
	if hidden := running - min(running, shown); hidden > 0 {
		rows = append(rows, styleDim.Render(fmt.Sprintf("… +%d more", hidden)))
	}
	return rows
}

func formatActivity(a protocol.ActiveBuild, elapsed time.Duration) string {
	clock := ""
	if elapsed >= time.Second {
		clock = " " + glyphClock + " " + formatClock(elapsed)
	}
	var b strings.Builder
	switch a.Kind {
	case "fetch", "upload":
		arrow, dir := glyphDown, "from"
		if a.Kind == "upload" {
			arrow, dir = glyphUp, "to"
		}
		switch a.Status {
		case "":
			b.WriteString(styleRunning.Render(arrow + " " + glyphRunning + " " + a.Name))
			if a.Host != "" {
				b.WriteString(" " + dir + " " + styleHost.Render(a.Host))
			}
			if a.BytesExp > 0 {
				fmt.Fprintf(&b, " %s/%s", formatBytes(a.BytesDone), formatBytes(a.BytesExp))
			}
			b.WriteString(clock)
		default:
			b.WriteString(styleOK.Render(arrow + " " + glyphDone + " " + a.Name))
			detail := ""
			if a.BytesDone > 0 {
				detail += " " + formatBytes(a.BytesDone)
			}
			detail += clock
			b.WriteString(styleDim.Render(detail))
		}
	default:
		host := ""
		if a.Host != "" {
			host = " on " + styleHost.Render(a.Host)
		}
		switch a.Status {
		case "":
			b.WriteString(styleRunning.Render(glyphRunning + " " + a.Name))
			b.WriteString(host)
			if a.Phase != "" {
				b.WriteString(" " + styleBold.Render("("+a.Phase+")"))
			}
			b.WriteString(clock)
		case "failed":
			b.WriteString(styleErr.Render(glyphWarn + " " + a.Name))
			b.WriteString(host)
			msg := " failed"
			if elapsed >= time.Second {
				msg += " after " + glyphClock + " " + formatClock(elapsed)
			}
			if a.Phase != "" {
				msg += " in " + a.Phase
			}
			b.WriteString(styleErrDim.Render(msg))
		default:
			b.WriteString(styleOK.Render(glyphDone + " " + a.Name))
			if a.Host != "" {
				b.WriteString(styleDim.Render(" on " + a.Host))
			}
			b.WriteString(styleDim.Render(clock))
		}
	}
	return b.String()
}

// statCells renders nom's summary cells: builds ⏵ running, ✔ done, ⏸ planned
// (and ⚠ failed), then downloads ↓ ⏵, ↓ ✔, ↓ ⏸. Non-zero numbers are bold.
func statCells(s *protocol.BuildStats) []string {
	if s == nil {
		return nil
	}
	cell := func(st lipgloss.Style, glyph string, n int64) string {
		if n > 0 {
			st = st.Bold(true)
		} else {
			st = st.Bold(false)
		}
		return st.Render(fmt.Sprintf("%s %d", glyph, n))
	}
	yellow := lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	green := lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	blue := lipgloss.NewStyle().Foreground(lipgloss.Color("4"))
	red := lipgloss.NewStyle().Foreground(lipgloss.Color("1"))

	var cells []string
	if s.Expected > 0 || s.Running > 0 || s.Done > 0 || s.Failed > 0 {
		planned := max(s.Expected-s.Done-s.Running-s.Failed, 0)
		cells = append(cells,
			cell(yellow, glyphRunning, s.Running),
			cell(green, glyphDone, s.Done),
			cell(blue, glyphPlanned, planned),
		)
		if s.Failed > 0 {
			cells = append(cells, cell(red, glyphWarn, s.Failed))
		}
	}
	if s.FetchExpected > 0 || s.FetchRunning > 0 || s.FetchDone > 0 {
		planned := max(s.FetchExpected-s.FetchDone-s.FetchRunning, 0)
		cells = append(cells,
			cell(yellow, glyphDown+" "+glyphRunning, s.FetchRunning),
			cell(green, glyphDown+" "+glyphDone, s.FetchDone),
			cell(blue, glyphDown+" "+glyphPlanned, planned),
		)
	}
	return cells
}

// formatClock renders durations like nom: 7s, 1m02s, 1h02m03s.
func formatClock(d time.Duration) string {
	s := int(d.Round(time.Second).Seconds())
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm%02ds", s/60, s%60)
	default:
		return fmt.Sprintf("%dh%02dm%02ds", s/3600, (s/60)%60, s%60)
	}
}

// formatFinalLocked prints the deploy result: an aligned host table, each
// changed host's dix block, and a one-line total.
//
//	beef        deployed    33s  ~1
//	terebithia  unchanged    9s
//
//	beef
//	CHANGED (1)
//	[C.] stoker 9f65a6d -> e97e598
//
//	1 deployed, 1 unchanged in 1m31s
func (u *deployUI) formatFinalLocked(width int) []string {
	var lines []string
	for _, sec := range u.finalSectionsLocked() {
		if sec.diff != nil && len(lines) > 0 && lines[len(lines)-1] != "" {
			lines = append(lines, "")
		}
		lines = append(lines, sec.header)
		if sec.diff != nil {
			lines = append(lines, formatDiffLines(sec.diff, width, "")...)
			lines = append(lines, "")
		}
	}
	if summary := u.formatFinalSummaryLocked(); summary != "" {
		if len(lines) > 0 && lines[len(lines)-1] != "" {
			lines = append(lines, "")
		}
		lines = append(lines, summary)
	}
	for i, l := range lines {
		lines[i] = fitSingleLine(l, width)
	}
	return lines
}

type finalSection struct {
	header string
	diff   *protocol.ClosureDiff // nil when there is no package diff to show
}

// finalSectionsLocked yields one section per host: a header line plus that
// host's diff, if any.
func (u *deployUI) finalSectionsLocked() []finalSection {
	out := make([]finalSection, 0, len(u.order))
	for _, name := range u.order {
		np := u.nodes[name]
		sec := finalSection{header: styleNode.Render(name) + " " + nodeResult(np)}
		if np.status == "ok" && np.diff != nil {
			if c := formatDiffCounts(np.diff); c != "" {
				sec.header += " " + c
			}
			if len(formatDiffLines(np.diff, 0, "")) > 0 {
				sec.diff = np.diff
			}
		}
		out = append(out, sec)
	}
	return out
}

func (u *deployUI) formatFinalSummaryLocked() string {
	var deployed, unchanged, dryRun, canceled, failed int
	for _, name := range u.order {
		np := u.nodes[name]
		switch {
		case !np.finished:
			canceled++
		case np.status == "ok":
			deployed++
		case np.status == "skipped":
			unchanged++
		case np.status == "dry_run":
			dryRun++
		default:
			failed++
		}
	}

	var parts []string
	add := func(n int, st lipgloss.Style, label string) {
		if n > 0 {
			parts = append(parts, st.Render(fmt.Sprintf("%d %s", n, label)))
		}
	}
	add(deployed, styleOK, "deployed")
	add(dryRun, styleWarn, "would deploy")
	add(unchanged, styleDim, "unchanged")
	add(canceled, styleWarn, "canceled")
	add(failed, styleErr, "failed")
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, styleDim.Render(", ")) + styleDim.Render(" in "+formatClock(time.Since(u.startedAt)))
}

// nodeState is a node's outcome as a single colored word.
func nodeState(np *nodeProgress) string {
	switch {
	case !np.finished:
		return styleWarn.Render("canceled")
	case np.status == "ok":
		return styleOK.Render("deployed")
	case np.status == "skipped":
		return styleDim.Render("unchanged")
	case np.status == "dry_run":
		return styleWarn.Render("would deploy")
	default:
		return styleErr.Render(strings.ReplaceAll(firstNonEmpty(np.status, "failed"), "_", " "))
	}
}

func nodeDuration(np *nodeProgress) string {
	if np.durationMS <= 0 {
		return ""
	}
	return formatClock(time.Duration(np.durationMS) * time.Millisecond)
}

// nodeResult is the outcome plus duration, e.g. "deployed 49s".
func nodeResult(np *nodeProgress) string {
	if d := nodeDuration(np); d != "" {
		return nodeState(np) + " " + styleDim.Render(d)
	}
	return nodeState(np)
}

func formatDiffCounts(d *protocol.ClosureDiff) string {
	if d == nil {
		return ""
	}
	var parts []string
	if len(d.Updated) > 0 {
		parts = append(parts, styleWarn.Render(fmt.Sprintf("~%d", len(d.Updated))))
	}
	if len(d.Added) > 0 {
		parts = append(parts, styleOK.Render(fmt.Sprintf("+%d", len(d.Added))))
	}
	if len(d.Removed) > 0 {
		parts = append(parts, styleErrDim.Render(fmt.Sprintf("-%d", len(d.Removed))))
	}
	return strings.Join(parts, " ")
}

func fitSingleLine(s string, width int) string {
	if width <= 0 || ansi.StringWidth(s) <= width {
		return s
	}
	return ansi.Truncate(s, width, "…")
}

// formatLogBody cleans and styles a build log line without leading arrows.
func formatLogBody(msg string) (string, bool) {
	s := strings.TrimSpace(msg)
	if s == "" || isNoisyLogLine(s) {
		return "", false
	}
	if strings.ContainsAny(s, "\n\x1b") {
		// Multi-line or already-colored output (nix errors with log tails) passes through untouched.
		return s, true
	}
	if strings.HasPrefix(s, "building '/nix/store/") {
		s = "building " + strings.TrimSuffix(shortStoreName(strings.Trim(strings.TrimPrefix(s, "building "), "'.")), ".drv")
	}
	switch {
	case strings.HasPrefix(s, "warning:") || strings.HasPrefix(s, "Warning:"):
		return styleWarn.Render(s), true
	case strings.HasPrefix(s, "error:") || strings.HasPrefix(s, "Error:"):
		return styleErrDim.Render(s), true
	case strings.HasPrefix(s, "pushing ") || strings.HasPrefix(s, "cache push"):
		return cleanBuildSummary(s), true
	default:
		return s, true
	}
}

func isNoisyLogLine(s string) bool {
	return strings.HasPrefix(s, "remote:") ||
		strings.HasPrefix(s, "From ") ||
		strings.HasPrefix(s, "* branch") ||
		strings.HasPrefix(s, "* [new") ||
		strings.HasPrefix(s, "warning: redirecting to ")
}

func cleanBuildSummary(s string) string {
	if left, right, ok := strings.Cut(s, " -> "); ok {
		return left + " → " + shortStoreName(strings.TrimSpace(right))
	}
	if idx := strings.Index(s, "/nix/store/"); idx >= 0 {
		end := idx + len("/nix/store/")
		for end < len(s) && s[end] != ' ' && s[end] != '\'' && s[end] != '"' {
			end++
		}
		return s[:idx] + shortStoreName(s[idx:end]) + s[end:]
	}
	return s
}

func formatBuildSummary(s string) string {
	cleaned := strings.Replace(cleanBuildSummary(s), " derivations ", " drvs ", 1)
	if left, right, ok := strings.Cut(cleaned, " → "); ok {
		return left + " " + styleDim.Render("→") + " " + styleOK.Render(right)
	}
	return cleaned
}

func renderEventLine(out io.Writer, ev protocol.Event) {
	ts := styleDim.Render(ev.Timestamp.Local().Format("15:04:05"))

	target := styleDim.Render(fmt.Sprintf("%-14s", "coordinator"))
	if ev.Node != "" {
		target = styleNode.Render(fmt.Sprintf("%-14s", ev.Node))
	}

	phase := stylePhase.Render(fmt.Sprintf("%-8s", string(ev.Phase)))

	dur := ""
	if ev.DurationMS > 0 {
		dur = styleDim.Render(" (" + formatDuration(ev.DurationMS) + ")")
	}

	if ev.Error != "" {
		_, _ = fmt.Fprintf(out, "%s %s %s %s%s\n", ts, target, phase, styleErr.Render("ERROR: "+cleanError(ev.Error)), dur)
		return
	}

	msg := ev.Msg
	switch ev.Status {
	case "ok":
		msg = styleOK.Render("✓ " + firstNonEmpty(msg, "ok"))
	case "skipped":
		msg = styleDim.Render("· " + firstNonEmpty(msg, "skipped"))
	case "dry_run":
		msg = styleWarn.Render("○ " + firstNonEmpty(msg, "dry-run"))
	case "failed", "rolled_back":
		msg = styleErr.Render("✗ " + firstNonEmpty(msg, ev.Status))
	case "":
	default:
		if msg != "" {
			msg = styleWarn.Render(ev.Status + ": " + msg)
		} else {
			msg = styleWarn.Render(ev.Status)
		}
	}

	_, _ = fmt.Fprintf(out, "%s %s %s %s%s\n", ts, target, phase, msg, dur)
}

// --- Aligned compact views (zero horizontal overflow) ---

func renderStatus(rawOut io.Writer, resp *protocol.FleetStatusResponse) {
	out := termWriter(rawOut)
	width := terminalWidth(rawOut)
	if len(resp.Nodes) == 0 {
		_, _ = fmt.Fprintln(out, styleDim.Render("no nodes configured"))
		return
	}

	nameW, sysW, roleW := 0, 0, 0
	for _, n := range resp.Nodes {
		nameW = max(nameW, len(n.Node))
		sysW = max(sysW, len(n.System))
		roleW = max(roleW, len(n.Role))
	}

	for _, n := range resp.Nodes {
		var icon, stateNote string
		switch {
		case !n.Reachable:
			icon = styleErr.Render("✗")
			stateNote = styleErrDim.Render("unreachable")
		case n.Active != nil:
			icon = styleWarn.Render("◐")
			elapsed := time.Since(n.Active.StartedAt).Round(time.Second)
			if elapsed < 0 {
				elapsed = 0
			}
			parts := []string{string(n.Active.Phase)}
			if n.Active.Rev != "" {
				parts = append(parts, shortRev(n.Active.Rev))
			}
			parts = append(parts, elapsed.String())
			stateNote = styleWarn.Render(strings.Join(parts, " · "))
		case n.Pending != nil:
			icon = styleWarn.Render("◐")
			stateNote = styleWarn.Render(string(n.Pending.Status))
		default:
			icon = styleOK.Render("●")
			if n.LastDeployAt != nil {
				stateNote = styleDim.Render(formatRelativeTime(*n.LastDeployAt))
			}
		}

		header := fmt.Sprintf("%s %s  %s  %s",
			icon,
			styleBold.Render(fmt.Sprintf("%-*s", nameW, n.Node)),
			fmt.Sprintf("%-*s", sysW, n.System),
			styleDim.Render(fmt.Sprintf("%-*s", roleW, n.Role)),
		)
		if stateNote != "" {
			header += "  " + stateNote
		}
		writeWrapped(out, header, width, "  ")

		var details []string
		if n.CurrentSystem != "" {
			details = append(details, styleDim.Render(shortStoreName(n.CurrentSystem)))
		}
		if n.LastRev != "" {
			details = append(details, styleAccent.Render(shortRev(n.LastRev)))
		}
		if !n.Reachable && n.Error != "" {
			details = append(details, styleErrDim.Render(cleanError(n.Error)))
		}
		if len(details) > 0 {
			writeWrapped(out, "  "+strings.Join(details, styleDim.Render(" · ")), width, "  ")
		}
	}
}

func formatRelativeTime(t time.Time) string {
	d := max(time.Since(t), 0)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	default:
		return t.Local().Format("Jan 02")
	}
}

func renderDiff(rawOut io.Writer, resp *protocol.DiffResponse) {
	out := termWriter(rawOut)
	width := terminalWidth(rawOut)
	_, _ = fmt.Fprintf(out, "%s %s\n", styleDim.Render("rev"), styleAccent.Render(shortRev(resp.Rev)))
	if len(resp.Nodes) == 0 {
		_, _ = fmt.Fprintln(out, styleDim.Render("no nodes matched"))
		return
	}

	nameW, platW, stW := 0, 0, 0
	statuses := make([]string, len(resp.Nodes))
	details := make([]string, len(resp.Nodes))
	for i, n := range resp.Nodes {
		switch {
		case n.Error != "":
			statuses[i] = styleErr.Render("✗ error")
			details[i] = styleErrDim.Render(cleanError(n.Error))
		case n.Changed:
			statuses[i] = styleWarn.Render("● changed")
			if n.Diff != nil && n.Diff.Summary != "" {
				details[i] = n.Diff.Summary
			} else {
				details[i] = styleDim.Render(shortStoreName(n.TargetPath))
			}
		default:
			statuses[i] = styleDim.Render("· unchanged")
			details[i] = styleDim.Render(shortStoreName(n.TargetPath))
		}
		nameW = max(nameW, len(n.Node))
		platW = max(platW, len(n.Platform))
		stW = max(stW, lipgloss.Width(statuses[i]))
	}

	for i, n := range resp.Nodes {
		stPad := strings.Repeat(" ", max(0, stW-lipgloss.Width(statuses[i])))
		line := fmt.Sprintf("%s  %s  %s%s  %s",
			styleBold.Render(fmt.Sprintf("%-*s", nameW, n.Node)),
			styleDim.Render(fmt.Sprintf("%-*s", platW, n.Platform)),
			statuses[i], stPad,
			details[i],
		)
		writeWrapped(out, line, width, "  ")
		if n.Changed && n.Diff != nil {
			renderPackageDiff(out, n.Diff, width)
		}
	}
}

// renderPackageDiff prints a compact, dix/nh-style indented package change list.
func renderPackageDiff(out io.Writer, d *protocol.ClosureDiff, width int) {
	for _, line := range formatDiffLines(d, width, "  ") {
		_, _ = fmt.Fprintln(out, line)
	}
}

// dix colors (manic-systems/dix src/render.rs).
var (
	dixYellow  = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	dixRed     = lipgloss.NewStyle().Foreground(lipgloss.Color("1"))
	dixGreen   = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	dixCyan    = lipgloss.NewStyle().Foreground(lipgloss.Color("14"))
	dixMagenta = lipgloss.NewStyle().Foreground(lipgloss.Color("5"))
	dixBlueIt  = lipgloss.NewStyle().Foreground(lipgloss.Color("4")).Italic(true)
)

// dixSizeNoise mirrors dix: per-package size deltas at or below 8 KiB are not shown.
const dixSizeNoise = 8 * 1024

// formatDiffLines renders one host's closure diff exactly like dix:
//
//	CHANGED (2)
//	[U.] linux-firmware 20260221 -> 20260309, +9.67 KiB
//	[C*] source         -9.67 KiB
//
//	PATHS: 7529 -> 7536 (+5054, -5047)
//	SIZE: 1.2 GiB -> 1.3 GiB (+12 MiB)
func formatDiffLines(d *protocol.ClosureDiff, width int, indent string) []string {
	hasChanges := len(d.Updated) > 0 || len(d.Added) > 0 || len(d.Removed) > 0
	hasMetrics := d.FromPaths > 0 || d.ToPaths > 0 || d.FromBytes > 0 || d.ToBytes > 0
	if !hasChanges && !hasMetrics {
		return nil
	}

	nameW := 0
	for _, group := range [][]protocol.PackageChange{d.Updated, d.Added, d.Removed} {
		for _, pc := range group {
			nameW = max(nameW, len(pc.Name))
		}
	}
	nameW++

	var lines []string
	contIndent := indent + "     "
	groups := []struct {
		title string
		items []protocol.PackageChange
	}{{"CHANGED", d.Updated}, {"ADDED", d.Added}, {"REMOVED", d.Removed}}
	for _, g := range groups {
		if len(g.items) == 0 {
			continue
		}
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, indent+styleBold.Render(g.title)+" "+styleDim.Render(fmt.Sprintf("(%d)", len(g.items))))
		for _, pc := range g.items {
			lines = append(lines, wrapLines(indent+formatDixRow(pc, nameW), width, contIndent)...)
		}
	}

	if hasMetrics {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, formatClosureMetrics(d, indent)...)
	}
	if d.Hidden > 0 {
		lines = append(lines, "", indent+styleBold.Render("NOTE")+styleDim.Render(fmt.Sprintf(": %d hidden (size-only changes under 1 MiB)", d.Hidden)))
	}
	return lines
}

func dixStatus(pc protocol.PackageChange) string {
	switch firstNonEmpty(pc.Status, legacyStatus(pc)) {
	case "upgraded":
		return dixCyan.Bold(true).Render("U")
	case "downgraded":
		return dixMagenta.Bold(true).Render("D")
	case "added":
		return dixGreen.Bold(true).Render("A")
	case "removed":
		return dixRed.Bold(true).Render("R")
	default:
		return dixYellow.Bold(true).Render("C")
	}
}

// legacyStatus infers a status for diffs from coordinators/agents that predate dix-style fields.
func legacyStatus(pc protocol.PackageChange) string {
	switch {
	case pc.OldVersion == "" && pc.NewVersion != "":
		return "added"
	case pc.NewVersion == "" && pc.OldVersion != "":
		return "removed"
	}
	return "changed"
}

func dixSelection(sel string) string {
	switch sel {
	case "selected":
		return styleBold.Render("*")
	case "newly_selected":
		return styleBold.Render("+")
	case "newly_unselected":
		return "-"
	default:
		return "."
	}
}

func formatDixRow(pc protocol.PackageChange, nameW int) string {
	name := fmt.Sprintf("%-*s", nameW, pc.Name)
	if pc.Selection == "unselected" || pc.Selection == "newly_unselected" {
		name = styleDim.Render(name)
	}
	row := "[" + dixStatus(pc) + dixSelection(pc.Selection) + "] " + name

	versions := pc.Versions
	if versions == nil && (pc.OldVersion != "" || pc.NewVersion != "") {
		versions = []protocol.VersionDiff{{Old: pc.OldVersion, New: pc.NewVersion, OldCount: boolCount(pc.OldVersion != ""), NewCount: boolCount(pc.NewVersion != "")}}
	}
	oldStr, newStr := formatDixVersions(versions, pc.Omitted)

	size := ""
	if pc.SizeDelta > dixSizeNoise {
		size = dixCyan.Render("+" + formatBytes(pc.SizeDelta))
	} else if pc.SizeDelta < -dixSizeNoise {
		size = dixMagenta.Render(formatSignedBytes(pc.SizeDelta))
	}

	ver := oldStr
	if oldStr != "" && newStr != "" {
		ver += " -> "
	}
	ver += newStr
	switch {
	case ver != "" && size != "":
		return row + ver + ", " + size
	case ver != "":
		return row + ver
	default:
		return row + size
	}
}

func boolCount(b bool) int {
	if b {
		return 1
	}
	return 0
}

func formatDixVersions(diffs []protocol.VersionDiff, omitted bool) (string, string) {
	var olds, news []string
	for _, d := range diffs {
		switch {
		case d.OldCount == 0:
			news = append(news, dixVersion(d.New, dixGreen)+dixAmount(d.NewCount, dixGreen))
		case d.NewCount == 0:
			olds = append(olds, dixVersion(d.Old, dixRed)+dixAmount(d.OldCount, dixRed))
		case d.Old == d.New:
			olds = append(olds, dixVersion(d.Old, dixYellow)+dixAmount(d.OldCount, dixRed))
			news = append(news, dixVersion(d.New, dixYellow)+dixAmount(d.NewCount, dixGreen))
		default:
			o, n := formatVersionDiff(d.Old, d.New)
			oa, na := dixAmount(d.OldCount, dixYellow), dixAmount(d.NewCount, dixYellow)
			if d.OldCount != d.NewCount {
				oa, na = dixAmount(d.OldCount, dixRed), dixAmount(d.NewCount, dixGreen)
			}
			olds = append(olds, o+oa)
			news = append(news, n+na)
		}
	}
	if omitted {
		u := dixBlueIt.Render("<unchanged>")
		olds = append(olds, u)
		news = append(news, u)
	}
	return strings.Join(olds, ", "), strings.Join(news, ", ")
}

func dixVersion(v string, st lipgloss.Style) string {
	if v == "" {
		return st.Render("<none>")
	}
	var b strings.Builder
	for _, p := range nix.VersionPieces(v) {
		if p.Sep {
			b.WriteString(p.Text)
		} else {
			b.WriteString(st.Render(p.Text))
		}
	}
	return b.String()
}

func dixAmount(n int, st lipgloss.Style) string {
	if n <= 1 {
		return ""
	}
	return " ×" + st.Render(fmt.Sprint(n))
}

// formatVersionDiff colors two versions like dix: shared leading and trailing
// components yellow, differing components red (old) and green (new), with a
// character-level split inside a changed component.
func formatVersionDiff(oldVer, newVer string) (string, string) {
	if oldVer == "" || newVer == "" {
		return dixVersion(oldVer, dixRed), dixVersion(newVer, dixGreen)
	}
	op, np := nix.VersionPieces(oldVer), nix.VersionPieces(newVer)
	prefix := 0
	for prefix < min(len(op), len(np)) && op[prefix] == np[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < min(len(op), len(np))-prefix && op[len(op)-1-suffix] == np[len(np)-1-suffix] {
		suffix++
	}

	var ob, nb strings.Builder
	piece := func(b *strings.Builder, p nix.VersionPiece, st lipgloss.Style) {
		if p.Sep {
			b.WriteString(p.Text)
		} else {
			b.WriteString(st.Render(p.Text))
		}
	}
	for _, p := range op[:prefix] {
		piece(&ob, p, dixYellow)
		piece(&nb, p, dixYellow)
	}
	oMid, nMid := op[prefix:len(op)-suffix], np[prefix:len(np)-suffix]
	for i := range max(len(oMid), len(nMid)) {
		switch {
		case i >= len(nMid):
			piece(&ob, oMid[i], dixRed)
		case i >= len(oMid):
			piece(&nb, nMid[i], dixGreen)
		case oMid[i] == nMid[i]:
			piece(&ob, oMid[i], dixYellow)
			piece(&nb, nMid[i], dixYellow)
		case oMid[i].Sep || nMid[i].Sep:
			piece(&ob, oMid[i], dixRed)
			piece(&nb, nMid[i], dixGreen)
		default:
			o, n := charDiff(oMid[i].Text, nMid[i].Text)
			ob.WriteString(o)
			nb.WriteString(n)
		}
	}
	for _, p := range op[len(op)-suffix:] {
		piece(&ob, p, dixYellow)
		piece(&nb, p, dixYellow)
	}
	return ob.String(), nb.String()
}

// charDiff splits a changed component at its first differing character:
// the shared head stays yellow, the rest goes red/green. Long, wholly
// different components (hashes) are shown whole.
func charDiff(o, n string) (string, string) {
	i := 0
	for i < min(len(o), len(n)) && o[i] == n[i] {
		i++
	}
	if i == 0 {
		return dixRed.Render(o), dixGreen.Render(n)
	}
	head := dixYellow.Render(o[:i])
	return head + dixRed.Render(o[i:]), head + dixGreen.Render(n[i:])
}

func formatClosureMetrics(d *protocol.ClosureDiff, indent string) []string {
	var lines []string
	if d.FromPaths > 0 || d.ToPaths > 0 {
		lines = append(lines, fmt.Sprintf("%s%s: %s -> %s (%s, %s)",
			indent,
			styleBold.Render("PATHS"),
			dixRed.Render(fmt.Sprint(d.FromPaths)),
			dixGreen.Render(fmt.Sprint(d.ToPaths)),
			dixGreen.Render(fmt.Sprintf("+%d", d.AddedPaths)),
			dixRed.Render(fmt.Sprintf("-%d", d.RemovedPaths)),
		))
	}
	if d.FromBytes > 0 || d.ToBytes > 0 {
		delta := d.ToBytes - d.FromBytes
		var deltaStr string
		switch {
		case delta > 0:
			deltaStr = "+" + dixGreen.Render(formatBytes(delta))
		case delta < 0:
			deltaStr = dixRed.Render(formatSignedBytes(delta))
		default:
			deltaStr = formatBytes(0)
		}
		lines = append(lines, fmt.Sprintf("%s%s: %s -> %s (%s)",
			indent,
			styleBold.Render("SIZE"),
			dixRed.Render(formatBytes(d.FromBytes)),
			dixGreen.Render(formatBytes(d.ToBytes)),
			deltaStr,
		))
	}
	return lines
}

func formatBytes(b int64) string {
	const unit = 1024
	abs := b
	if abs < 0 {
		abs = -abs
	}
	if abs < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := abs / unit; n >= unit && exp < 3; n /= unit {
		div *= unit
		exp++
	}
	suffixes := []string{"KiB", "MiB", "GiB", "TiB"}
	val := float64(b) / float64(div)
	if val >= 10 || val <= -10 {
		return fmt.Sprintf("%.1f %s", val, suffixes[exp])
	}
	return fmt.Sprintf("%.2f %s", val, suffixes[exp])
}

func formatSignedBytes(b int64) string {
	if b > 0 {
		return "+" + formatBytes(b)
	}
	if b < 0 {
		return "-" + formatBytes(-b)
	}
	return "0 B"
}

func renderRollback(rawOut io.Writer, resp *protocol.RollbackResponse) {
	out := termWriter(rawOut)
	width := terminalWidth(rawOut)

	nameW := 0
	for _, r := range resp.Results {
		nameW = max(nameW, len(r.Node))
	}
	for _, r := range resp.Results {
		var badge, detail string
		if r.Error != "" {
			badge = styleErr.Render("✗ failed")
			detail = styleErrDim.Render(cleanError(r.Error))
		} else {
			badge = styleWarn.Render("↺ " + r.Status)
			detail = styleDim.Render(shortStoreName(r.PreviousPath))
		}
		line := fmt.Sprintf("%s  %s  %s",
			styleBold.Render(fmt.Sprintf("%-*s", nameW, r.Node)),
			badge,
			detail,
		)
		writeWrapped(out, line, width, "  ")
	}
}

func renderHistory(rawOut io.Writer, entries []protocol.HistoryEntry) {
	out := termWriter(rawOut)
	width := terminalWidth(rawOut)
	if len(entries) == 0 {
		_, _ = fmt.Fprintln(out, styleDim.Render("no deploy history yet"))
		return
	}

	// Show newest first.
	ordered := slices.Clone(entries)
	slices.Reverse(ordered)

	nameW, stW := 0, 0
	badges := make([]string, len(ordered))
	for i, e := range ordered {
		badges[i] = renderHistoryStatus(e.Status)
		nameW = max(nameW, len(e.Node))
		stW = max(stW, lipgloss.Width(badges[i]))
	}

	for i, e := range ordered {
		stPad := strings.Repeat(" ", max(0, stW-lipgloss.Width(badges[i])))
		summary := ""
		if e.Error != "" {
			summary = styleErrDim.Render(cleanError(e.Error))
		} else if e.Diff != nil && e.Diff.Summary != "" {
			summary = styleDim.Render(e.Diff.Summary)
		}
		line := fmt.Sprintf("%s  %s  %s%s  %s  %s  %s",
			styleDim.Render(e.Timestamp.Local().Format("Jan 02 15:04")),
			styleBold.Render(fmt.Sprintf("%-*s", nameW, e.Node)),
			badges[i], stPad,
			styleDim.Render(fmt.Sprintf("%-10s", shortRev(e.Rev))),
			styleDim.Render(fmt.Sprintf("%5s", formatDuration(e.DurationMS))),
			summary,
		)
		writeWrapped(out, line, width, "  ")
	}
}

func renderValidLine(out io.Writer, text string) {
	_, _ = fmt.Fprintf(out, "%s %s\n", styleOK.Render("✓"), text)
}

func renderHistoryStatus(status string) string {
	switch strings.ToLower(status) {
	case "ok", "confirmed":
		return styleOK.Render("✓ " + status)
	case "rolled_back":
		return styleWarn.Render("↺ " + status)
	default:
		return styleErr.Render("✗ " + status)
	}
}

// wrapLines wraps s to width while preserving ANSI styling, indenting
// continuation lines so nothing is ever cut off on narrow terminals.
func wrapLines(s string, width int, contIndent string) []string {
	if width <= 0 || ansi.StringWidth(s) <= width {
		return strings.Split(s, "\n")
	}
	wrapped := ansi.Wrap(s, width, " /:")
	parts := strings.Split(wrapped, "\n")
	if len(parts) <= 1 || contIndent == "" {
		return parts
	}
	contW := width - len(contIndent)
	if contW < 10 {
		return parts
	}
	out := make([]string, 0, len(parts))
	out = append(out, parts[0])
	rest := strings.TrimLeft(strings.Join(parts[1:], " "), " ")
	for line := range strings.SplitSeq(ansi.Wrap(rest, contW, " /:"), "\n") {
		out = append(out, contIndent+strings.TrimLeft(line, " "))
	}
	return out
}

func writeWrapped(out io.Writer, s string, width int, contIndent string) {
	for _, line := range wrapLines(s, width, contIndent) {
		_, _ = fmt.Fprintln(out, line)
	}
}

func shortRev(rev string) string {
	if rev == "" {
		return "-"
	}
	if len(rev) > 10 {
		return rev[:10]
	}
	return rev
}

// shortStoreName strips the 32-char Nix hash prefix for compact display.
func shortStoreName(p string) string {
	if p == "" {
		return "-"
	}
	base := filepath.Base(p)
	if len(base) > 33 && base[32] == '-' {
		return base[33:]
	}
	return base
}

var dialPrefixRe = regexp.MustCompile(`^agent [^:]+: (?:Get|Post) "[^"]+": `)

// cleanError strips redundant Go net/http URL wrappers for compact terminal display.
func cleanError(s string) string {
	s = strings.TrimSpace(s)
	s = dialPrefixRe.ReplaceAllString(s, "")
	if idx := strings.LastIndex(s, ": connect: "); idx >= 0 {
		return strings.TrimSpace(s[idx+len(": connect: "):])
	}
	return s
}

func formatDuration(ms int64) string {
	return fmt.Sprintf("%.1fs", float64(ms)/1000.0)
}

// renderHelp renders flush-left, ANSI-themed help output for a Cobra command.
func renderHelp(cmd *cobra.Command) {
	out := termWriter(cmd.OutOrStdout())

	desc := strings.TrimSpace(cmd.Long)
	if desc == "" {
		desc = strings.TrimSpace(cmd.Short)
	}
	if desc != "" {
		_, _ = fmt.Fprintln(out, desc)
		_, _ = fmt.Fprintln(out)
	}

	_, _ = fmt.Fprintln(out, styleBold.Render("USAGE"))
	_, _ = fmt.Fprintf(out, "  %s\n", styleAccent.Render(cmd.UseLine()))

	if cmd.HasAvailableSubCommands() {
		printCommands := func(title string, cmds []*cobra.Command) {
			if len(cmds) == 0 {
				return
			}
			_, _ = fmt.Fprintf(out, "\n%s\n", styleBold.Render(strings.ToUpper(title)))
			w := 0
			for _, c := range cmds {
				w = max(w, len(c.Name()))
			}
			for _, c := range cmds {
				_, _ = fmt.Fprintf(out, "  %s  %s\n",
					styleAccent.Render(fmt.Sprintf("%-*s", w, c.Name())),
					styleDim.Render(c.Short),
				)
			}
		}

		for _, g := range cmd.Groups() {
			var groupCmds []*cobra.Command
			for _, c := range cmd.Commands() {
				if c.IsAvailableCommand() && c.GroupID == g.ID {
					groupCmds = append(groupCmds, c)
				}
			}
			printCommands(g.Title, groupCmds)
		}
		var ungrouped []*cobra.Command
		for _, c := range cmd.Commands() {
			if c.IsAvailableCommand() && c.GroupID == "" {
				ungrouped = append(ungrouped, c)
			}
		}
		printCommands("Other Commands", ungrouped)
	}

	if cmd.HasAvailableLocalFlags() {
		_, _ = fmt.Fprintf(out, "\n%s\n", styleBold.Render("FLAGS"))
		var flags []*pflag.Flag
		cmd.NonInheritedFlags().VisitAll(func(f *pflag.Flag) {
			if !f.Hidden {
				flags = append(flags, f)
			}
		})
		renderFlags(out, flags)
	}

	if ex := strings.TrimSpace(cmd.Example); ex != "" {
		_, _ = fmt.Fprintf(out, "\n%s\n", styleBold.Render("EXAMPLES"))
		for line := range strings.SplitSeq(ex, "\n") {
			_, _ = fmt.Fprintf(out, "  %s\n", styleDim.Render(strings.TrimSpace(line)))
		}
	}
}

func renderFlags(out io.Writer, flags []*pflag.Flag) {
	labels := make([]string, len(flags))
	w := 0
	for i, f := range flags {
		lbl := "--" + f.Name
		if f.Shorthand != "" {
			lbl = "-" + f.Shorthand + ", " + lbl
		}
		labels[i] = lbl
		w = max(w, len(lbl))
	}
	for i, f := range flags {
		def := ""
		if f.DefValue != "" && f.DefValue != "false" && f.DefValue != "[]" {
			def = styleDim.Render(" (default " + f.DefValue + ")")
		}
		_, _ = fmt.Fprintf(out, "  %s  %s%s\n",
			stylePhase.Render(fmt.Sprintf("%-*s", w, labels[i])),
			f.Usage,
			def,
		)
	}
}
