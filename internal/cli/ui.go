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
	return colorprofile.NewWriter(w, os.Environ())
}

func isTTY(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(f.Fd())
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

// deployUI streams wrapped log lines into normal terminal scrollback above a
// compact, single-line-per-node status footer (immune to resize ghosting).
// When stdout is not a TTY, it falls back to plain streaming event lines.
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
	stopCh      chan struct{}
	stoppedCh   chan struct{}
}

type nodeProgress struct {
	name       string
	phase      protocol.EventPhase
	status     string
	stats      string
	buildStats *protocol.BuildStats
	diff       *protocol.ClosureDiff
	diffCounts string
	active     []protocol.ActiveBuild
	durationMS int64
	startedAt  time.Time
	finished   bool
	lastLog    string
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
		ui.stopCh = make(chan struct{})
		ui.stoppedCh = make(chan struct{})
		go ui.tickLoop()
	}
	return ui
}

func (u *deployUI) tickLoop() {
	defer close(u.stoppedCh)
	ticker := time.NewTicker(90 * time.Millisecond)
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
			u.renderFrameLocked(nil, false)
			u.mu.Unlock()
		}
	}
}

func (u *deployUI) Close() {
	if !u.tty || u.stopCh == nil {
		return
	}
	close(u.stopCh)
	<-u.stoppedCh
}

func (u *deployUI) HandleEvent(ev protocol.Event) {
	if !u.tty {
		renderEventLine(u.out, ev)
		return
	}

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
				line := fmt.Sprintf("%s %s %s", styleOK.Render(">"), styleDim.Render("commit"), styleAccent.Render(rev))
				scrollLines = append(scrollLines, wrapLines(line, width, "  ")...)
			} else {
				u.fetchMsg = ev.Msg
			}
		case protocol.PhaseDone:
			u.fetchMsg = ""
			if ev.Error != "" {
				scrollLines = append(scrollLines, wrapLines(styleErr.Render("✗ "+cleanError(ev.Error)), width, "  ")...)
			} else if len(u.order) == 0 {
				if ev.Status == "ok" {
					scrollLines = append(scrollLines, styleOK.Render("✓ "+firstNonEmpty(ev.Msg, "deploy complete")))
				} else {
					scrollLines = append(scrollLines, styleErr.Render("✗ "+firstNonEmpty(ev.Msg, "deploy failed")))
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

	np.phase = ev.Phase
	if ev.DurationMS > 0 {
		np.durationMS = ev.DurationMS
	}
	if ev.Active != nil {
		np.active = *ev.Active
	}
	if ev.BuildStats != nil {
		np.buildStats = ev.BuildStats
	}
	if ev.Diff != nil {
		np.diff = ev.Diff
		np.diffCounts = formatDiffCounts(ev.Diff)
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
		line := styleNode.Render(ev.Node) + " " + body
		scrollLines = append(scrollLines, wrapLines(line, width, "  ")...)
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
			if ev.Phase == protocol.PhaseBuild {
				if stats, rest := splitBuildStats(ev.Msg); stats != "" {
					np.stats = stats
					if rest != "" && ev.Active == nil {
						if formatted, ok := formatLogBody(rest); ok {
							emitScroll(formatted)
						}
					}
				} else if ev.Active == nil {
					if formatted, ok := formatLogBody(ev.Msg); ok {
						emitScroll(formatted)
					}
				}
			} else if ev.Phase == protocol.PhaseDiff {
				// Diff details are rendered cleanly in the final dix-style summary block.
			} else if ev.Phase == protocol.PhaseActivate && ev.Msg != "" {
				emitScroll(stylePhase.Render("activating"))
			} else if ev.Phase == protocol.PhaseRoute && ev.Msg != "" && !strings.Contains(ev.Msg, "(builder role)") {
				emitScroll(ev.Msg)
			}
		}
	}

	u.renderFrameLocked(scrollLines, false)
}

func (u *deployUI) renderFrameLocked(scrollLines []string, final bool) {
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
		if !final {
			treeLines := u.formatActiveTreeLocked(width)
			if u.hasLogs {
				footer = append(footer, styleDim.Render("---"))
			}
			footer = append(footer, treeLines...)
			nameW := 0
			for _, name := range u.order {
				nameW = max(nameW, len(name))
			}
			for _, name := range u.order {
				np := u.nodes[name]
				footer = append(footer, fitSingleLine(u.formatNodeFooter(np, nameW), width))
			}
		} else {
			if u.hasLogs {
				footer = append(footer, styleDim.Render("---"))
			}
			nameW := 0
			for _, name := range u.order {
				nameW = max(nameW, len(name))
			}
			prevHadDiff := false
			for i, name := range u.order {
				np := u.nodes[name]
				var diffLines []string
				if np.status == "ok" && np.diff != nil {
					diffLines = formatDiffLines(np.diff, width, "")
				}
				hasDiff := len(diffLines) > 0
				if i > 0 && (hasDiff || prevHadDiff) {
					footer = append(footer, styleDim.Render("---"))
				}
				footer = append(footer, fitSingleLine(u.formatNodeFinalHeader(np, nameW, hasDiff), width))
				if hasDiff {
					footer = append(footer, "")
					footer = append(footer, diffLines...)
				}
				prevHadDiff = hasDiff
			}
			if summary := u.formatFinalSummaryLocked(); summary != "" {
				footer = append(footer, styleDim.Render("---"))
				footer = append(footer, fitSingleLine(summary, width))
			}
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

func (u *deployUI) formatActiveTreeLocked(width int) []string {
	const maxPerNode = 5
	var activeNodes []*nodeProgress
	for _, name := range u.order {
		if np := u.nodes[name]; !np.finished && len(np.active) > 0 {
			activeNodes = append(activeNodes, np)
		}
	}
	if len(activeNodes) == 0 {
		return nil
	}

	showNodeHeader := len(activeNodes) > 1 || len(u.order) > 1
	var lines []string
	for _, np := range activeNodes {
		if showNodeHeader {
			lines = append(lines, fitSingleLine(styleDim.Render(np.name), width))
		}
		shown := min(len(np.active), maxPerNode)
		hasOverflow := len(np.active) > shown
		for i := range shown {
			act := np.active[i]
			conn := "├─"
			if i == shown-1 && !hasOverflow {
				conn = "└─"
			}
			label := act.Name
			if act.Kind == "fetch" {
				label = stylePhase.Render(act.Name)
			}
			phase := ""
			if act.Phase != "" {
				phase = " " + styleWarn.Render(act.Phase)
			}
			line := fmt.Sprintf("  %s %s%s", styleDim.Render(conn), label, phase)
			lines = append(lines, fitSingleLine(line, width))
		}
		if hasOverflow {
			line := fmt.Sprintf("  %s %s", styleDim.Render("└─"), styleDim.Render(fmt.Sprintf("… +%d more", len(np.active)-shown)))
			lines = append(lines, fitSingleLine(line, width))
		}
	}
	return lines
}

// formatLogBody cleans and styles a build log line without leading arrows.
func formatLogBody(msg string) (string, bool) {
	s := strings.TrimSpace(msg)
	if s == "" || isNoisyLogLine(s) {
		return "", false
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
	if deployed > 0 {
		parts = append(parts, styleOK.Render(fmt.Sprintf("%d deployed", deployed)))
	}
	if dryRun > 0 {
		parts = append(parts, styleWarn.Render(fmt.Sprintf("%d would deploy", dryRun)))
	}
	if unchanged > 0 {
		parts = append(parts, styleDim.Render(fmt.Sprintf("%d unchanged", unchanged)))
	}
	if canceled > 0 {
		parts = append(parts, styleWarn.Render(fmt.Sprintf("%d canceled", canceled)))
	}
	if failed > 0 {
		parts = append(parts, styleErr.Render(fmt.Sprintf("%d failed", failed)))
	}
	if len(parts) == 0 {
		return ""
	}

	elapsed := time.Since(u.startedAt)
	var dur string
	if elapsed >= time.Minute {
		dur = fmt.Sprintf("%dm%02ds", int(elapsed.Minutes()), int(elapsed.Seconds())%60)
	} else {
		dur = fmt.Sprintf("%.1fs", elapsed.Seconds())
	}

	return strings.Join(parts, "  ") + "  " + styleDim.Render(dur)
}

func (u *deployUI) formatNodeFinalHeader(np *nodeProgress, nameW int, hasDiff bool) string {
	var state string
	switch {
	case !np.finished:
		state = styleWarn.Render("canceled")
	case np.status == "ok":
		state = styleOK.Render("done")
	case np.status == "skipped":
		state = styleDim.Render("unchanged")
	case np.status == "dry_run":
		state = styleWarn.Render("dry-run")
	default:
		state = styleErr.Render(firstNonEmpty(np.status, "failed"))
	}
	dur := ""
	if np.durationMS > 0 {
		dur = "  " + styleDim.Render(formatDuration(np.durationMS))
	}
	name := np.name
	if !hasDiff {
		name = fmt.Sprintf("%-*s", nameW, np.name)
	}
	return fmt.Sprintf("%s  %s%s", styleNode.Render(name), state, dur)
}

func formatDiffCounts(d *protocol.ClosureDiff) string {
	var parts []string
	if len(d.Added) > 0 {
		parts = append(parts, styleOK.Render(fmt.Sprintf("+%d", len(d.Added))))
	}
	if len(d.Removed) > 0 {
		parts = append(parts, styleErrDim.Render(fmt.Sprintf("-%d", len(d.Removed))))
	}
	if len(d.Updated) > 0 {
		parts = append(parts, styleWarn.Render(fmt.Sprintf("~%d", len(d.Updated))))
	}
	return strings.Join(parts, " ")
}

func (u *deployUI) formatNodeFooter(np *nodeProgress, nameW int) string {
	var icon, state string
	switch {
	case !np.finished:
		icon = styleAccent.Render(spinnerFrames[u.frame%len(spinnerFrames)])
		switch np.phase {
		case protocol.PhaseActivate:
			state = styleNode.Render(string(np.phase))
		case protocol.PhaseBuild:
			state = styleAccent.Render(string(np.phase))
			if bs := formatBuildStats(np.buildStats, np.stats); bs != "" {
				state += "  " + bs
			}
		default:
			state = stylePhase.Render(string(np.phase))
		}
	case np.status == "ok":
		icon = styleOK.Render("✓")
		state = styleOK.Render("done")
		if np.diffCounts != "" {
			state += " " + np.diffCounts
		}
	case np.status == "skipped":
		icon = styleDim.Render("·")
		state = styleDim.Render("unchanged")
	case np.status == "dry_run":
		icon = styleWarn.Render("○")
		state = styleWarn.Render("dry-run")
	default:
		icon = styleErr.Render("✗")
		state = styleErr.Render(np.status)
	}

	dur := ""
	if np.durationMS > 0 {
		dur = styleDim.Render(" " + formatDuration(np.durationMS))
	} else if !np.finished {
		dur = styleDim.Render(fmt.Sprintf(" %.0fs", time.Since(np.startedAt).Seconds()))
	}

	return fmt.Sprintf("%s %s  %s%s", icon, styleBold.Render(fmt.Sprintf("%-*s", nameW, np.name)), state, dur)
}

// formatBuildStats renders nom-style colored build/fetch counters (▸ running | ✓ done | ⏸ queued).
func formatBuildStats(s *protocol.BuildStats, fallback string) string {
	if s == nil {
		if fallback == "" {
			return ""
		}
		return styleDim.Render(fallback)
	}
	sep := styleDim.Render(" | ")
	var parts []string
	if s.Expected > 0 || s.Running > 0 || s.Done > 0 {
		queued := max(s.Expected-s.Done-s.Running, 0)
		parts = append(parts,
			styleWarn.Render(fmt.Sprintf("▸ %d", s.Running)),
			styleOK.Render(fmt.Sprintf("✓ %d", s.Done)),
			stylePhase.Render(fmt.Sprintf("⏸ %d", queued)),
		)
	}
	if s.FetchExpected > 0 {
		parts = append(parts, stylePhase.Render(fmt.Sprintf("↓ %d/%d", s.FetchDone, s.FetchExpected)))
	}
	return strings.Join(parts, sep)
}

func fitSingleLine(s string, width int) string {
	if width <= 0 || ansi.StringWidth(s) <= width {
		return s
	}
	return ansi.Truncate(s, width, "…")
}

// splitBuildStats splits "↓ 3/12 ↑ 1/4  building foo" into ("↓ 3/12 ↑ 1/4", "building foo").
func splitBuildStats(msg string) (string, string) {
	if !strings.HasPrefix(msg, "↓ ") && !strings.HasPrefix(msg, "↑ ") {
		return "", msg
	}
	if stats, rest, ok := strings.Cut(msg, "  "); ok {
		return stats, rest
	}
	return msg, ""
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

// formatDiffLines renders dix-style package changes and closure metrics for one host.
func formatDiffLines(d *protocol.ClosureDiff, width int, indent string) []string {
	hasChanges := len(d.Updated) > 0 || len(d.Added) > 0 || len(d.Removed) > 0
	hasMetrics := d.FromPaths > 0 || d.ToPaths > 0 || d.FromBytes > 0 || d.ToBytes > 0
	if !hasChanges && !hasMetrics {
		return nil
	}

	const maxItems = 12
	var lines []string
	shown := 0
	total := len(d.Updated) + len(d.Added) + len(d.Removed)
	contIndent := indent + "    "

	if len(d.Updated) > 0 {
		lines = append(lines, indent+styleBold.Render("CHANGED"))
		tag := fmt.Sprintf("[%s*]", styleWarn.Render("C"))
		for _, u := range d.Updated {
			if shown >= maxItems {
				break
			}
			oldStyled, newStyled := formatVersionDiff(u.OldVersion, u.NewVersion)
			line := fmt.Sprintf("%s%s %s %s → %s", indent, tag, styleBold.Render(u.Name), oldStyled, newStyled)
			lines = append(lines, wrapLines(line, width, contIndent)...)
			shown++
		}
	}
	if len(d.Added) > 0 && shown < maxItems {
		lines = append(lines, indent+styleBold.Render("ADDED"))
		tag := fmt.Sprintf("[%s*]", styleOK.Render("A"))
		for _, a := range d.Added {
			if shown >= maxItems {
				break
			}
			ver := ""
			if a.NewVersion != "" {
				ver = " " + styleOK.Render(a.NewVersion)
			}
			line := fmt.Sprintf("%s%s %s%s", indent, tag, styleBold.Render(a.Name), ver)
			lines = append(lines, wrapLines(line, width, contIndent)...)
			shown++
		}
	}
	if len(d.Removed) > 0 && shown < maxItems {
		lines = append(lines, indent+styleBold.Render("REMOVED"))
		tag := fmt.Sprintf("[%s*]", styleErrDim.Render("R"))
		for _, r := range d.Removed {
			if shown >= maxItems {
				break
			}
			ver := ""
			if r.OldVersion != "" {
				ver = " " + styleErrDim.Render(r.OldVersion)
			}
			line := fmt.Sprintf("%s%s %s%s", indent, tag, styleBold.Render(r.Name), ver)
			lines = append(lines, wrapLines(line, width, contIndent)...)
			shown++
		}
	}
	if total > shown {
		lines = append(lines, styleDim.Render(fmt.Sprintf("%s… +%d more package changes", indent, total-shown)))
	}
	if metrics := formatClosureMetrics(d, indent); len(metrics) > 0 {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, metrics...)
	}
	return lines
}

// formatVersionDiff highlights any shared prefix in yellow and the changed suffix in red/green (like dix).
func formatVersionDiff(oldVer, newVer string) (string, string) {
	prefix := 0
	limit := min(len(oldVer), len(newVer))
	for prefix < limit && oldVer[prefix] == newVer[prefix] {
		prefix++
	}
	if prefix > 0 {
		shared := styleWarn.Render(oldVer[:prefix])
		return shared + styleErrDim.Render(oldVer[prefix:]), shared + styleOK.Render(newVer[prefix:])
	}
	return styleErrDim.Render(oldVer), styleOK.Render(newVer)
}

func formatClosureMetrics(d *protocol.ClosureDiff, indent string) []string {
	var lines []string
	if d.FromPaths > 0 || d.ToPaths > 0 {
		delta := ""
		if d.AddedPaths > 0 || d.RemovedPaths > 0 {
			delta = fmt.Sprintf(" (%s, %s)",
				styleOK.Render(fmt.Sprintf("+%d", d.AddedPaths)),
				styleErrDim.Render(fmt.Sprintf("-%d", d.RemovedPaths)),
			)
		}
		lines = append(lines, fmt.Sprintf("%sPATHS: %s → %s%s",
			indent,
			styleErrDim.Render(fmt.Sprintf("%d", d.FromPaths)),
			styleOK.Render(fmt.Sprintf("%d", d.ToPaths)),
			delta,
		))
	}
	if d.FromBytes > 0 || d.ToBytes > 0 {
		lines = append(lines, fmt.Sprintf("%sSIZE: %s → %s",
			indent,
			styleErrDim.Render(formatBytes(d.FromBytes)),
			styleOK.Render(formatBytes(d.ToBytes)),
		))
		delta := d.ToBytes - d.FromBytes
		diffStyle := styleOK
		if delta < 0 {
			diffStyle = styleErrDim
		}
		lines = append(lines, fmt.Sprintf("%sDIFF: %s",
			indent,
			diffStyle.Render(formatSignedBytes(delta)),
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
