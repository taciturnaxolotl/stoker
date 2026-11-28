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

// deployUI renders a live inline per-node progress block on a TTY, or plain
// streaming event lines when piped / in CI.
type deployUI struct {
	rawOut io.Writer
	out    io.Writer
	tty    bool

	mu        sync.Mutex
	order     []string
	nodes     map[string]*nodeProgress
	header    string
	doneLine  string
	linesUp   int
	frame     int
	stopCh    chan struct{}
	stoppedCh chan struct{}
}

type nodeProgress struct {
	name       string
	phase      protocol.EventPhase
	status     string
	msg        string
	errMsg     string
	diff       string
	durationMS int64
	startedAt  time.Time
	finished   bool
}

func newDeployUI(rawOut io.Writer) *deployUI {
	ui := &deployUI{
		rawOut: rawOut,
		out:    termWriter(rawOut),
		tty:    isTTY(rawOut),
		nodes:  make(map[string]*nodeProgress),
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
			u.redrawLocked(true)
			u.mu.Unlock()
			return
		case <-ticker.C:
			u.mu.Lock()
			u.frame++
			u.redrawLocked(false)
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

	if ev.Node == "" {
		switch ev.Phase {
		case protocol.PhaseFetch:
			if ev.Status == "ok" {
				u.header = fmt.Sprintf("%s %s", styleOK.Render("✓"), styleDim.Render(ev.Msg))
			} else {
				u.header = ev.Msg
			}
		case protocol.PhaseDone:
			if ev.Error != "" {
				u.doneLine = styleErr.Render("✗ " + cleanError(ev.Error))
			} else if len(u.order) == 0 {
				if ev.Status == "ok" {
					u.doneLine = styleOK.Render("✓ " + firstNonEmpty(ev.Msg, "deploy complete"))
				} else {
					u.doneLine = styleErr.Render("✗ " + firstNonEmpty(ev.Msg, "deploy failed"))
				}
			}
		}
		u.redrawLocked(false)
		return
	}

	np, ok := u.nodes[ev.Node]
	if !ok {
		np = &nodeProgress{name: ev.Node, startedAt: time.Now()}
		u.nodes[ev.Node] = np
		u.order = append(u.order, ev.Node)
	}

	np.phase = ev.Phase
	if ev.Msg != "" {
		np.msg = ev.Msg
	}
	if ev.Diff != nil && ev.Diff.Summary != "" {
		np.diff = ev.Diff.Summary
	}
	if ev.DurationMS > 0 {
		np.durationMS = ev.DurationMS
	}
	if ev.Error != "" {
		np.errMsg = cleanError(ev.Error)
		np.status = firstNonEmpty(ev.Status, "failed")
		np.finished = true
	} else {
		switch ev.Status {
		case "skipped", "dry_run", "failed", "rolled_back":
			np.status = ev.Status
			np.finished = true
		case "ok":
			if ev.Phase == protocol.PhaseConfirm {
				np.status = "ok"
				np.finished = true
			}
		}
	}

	u.redrawLocked(false)
}

func (u *deployUI) redrawLocked(final bool) {
	width := terminalWidth(u.rawOut)

	var lines []string
	if u.header != "" {
		if !strings.HasPrefix(u.header, "\x1b") && !strings.HasPrefix(u.header, "✓") {
			lines = append(lines, wrapLines(fmt.Sprintf("%s %s", styleAccent.Render(spinnerFrames[u.frame%len(spinnerFrames)]), styleDim.Render(u.header)), width, "  ")...)
		} else {
			lines = append(lines, wrapLines(u.header, width, "  ")...)
		}
	}

	nameW := 0
	for _, name := range u.order {
		nameW = max(nameW, len(name))
	}
	// Continuation indent aligns wrapped detail text cleanly under the detail column.
	detailIndent := strings.Repeat(" ", min(2+nameW+2+8+2, max(2, width/3)))

	for _, name := range u.order {
		np := u.nodes[name]
		var icon string
		switch {
		case !np.finished:
			icon = styleAccent.Render(spinnerFrames[u.frame%len(spinnerFrames)])
		case np.status == "ok":
			icon = styleOK.Render("✓")
		case np.status == "skipped":
			icon = styleDim.Render("·")
		case np.status == "dry_run":
			icon = styleWarn.Render("○")
		default:
			icon = styleErr.Render("✗")
		}

		paddedName := fmt.Sprintf("%-*s", nameW, np.name)
		phase := stylePhase.Render(fmt.Sprintf("%-8s", string(np.phase)))

		var detail string
		switch {
		case np.errMsg != "":
			detail = styleErrDim.Render(np.errMsg)
		case np.status == "skipped":
			detail = styleDim.Render("unchanged")
		case np.status == "ok" && np.diff != "":
			detail = styleOK.Render("confirmed") + " " + styleDim.Render(np.diff)
		case np.status == "ok":
			detail = styleOK.Render("confirmed")
		default:
			detail = styleDim.Render(np.msg)
		}

		dur := ""
		if np.durationMS > 0 {
			dur = styleDim.Render(" (" + formatDuration(np.durationMS) + ")")
		} else if !np.finished {
			dur = styleDim.Render(fmt.Sprintf(" (%.0fs)", time.Since(np.startedAt).Seconds()))
		}

		line := fmt.Sprintf("%s %s  %s  %s%s", icon, styleBold.Render(paddedName), phase, detail, dur)
		lines = append(lines, wrapLines(line, width, detailIndent)...)
	}

	if u.doneLine != "" {
		lines = append(lines, wrapLines(u.doneLine, width, "  ")...)
	}

	var buf strings.Builder
	buf.WriteString(ansiSyncStart)
	if u.linesUp > 0 {
		fmt.Fprintf(&buf, "\x1b[%dA", u.linesUp)
	}
	for _, line := range lines {
		buf.WriteString("\r\x1b[2K")
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	// Clear any leftover lines if the rendered block shrank.
	if extra := u.linesUp - len(lines); extra > 0 {
		for range extra {
			buf.WriteString("\r\x1b[2K\n")
		}
		fmt.Fprintf(&buf, "\x1b[%dA", extra)
	}
	if final {
		buf.WriteString(ansiShowCursor)
	}
	buf.WriteString(ansiSyncEnd)

	_, _ = io.WriteString(u.out, buf.String())
	u.linesUp = len(lines)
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

	nameW, sysW, roleW, healthW := 0, 0, 0, 0
	badges := make([]string, len(resp.Nodes))
	for i, n := range resp.Nodes {
		badges[i] = renderStatusBadge(n.Reachable, n.Pending)
		nameW = max(nameW, len(n.Node))
		sysW = max(sysW, len(n.System))
		roleW = max(roleW, len(n.Role))
		healthW = max(healthW, lipgloss.Width(badges[i]))
	}

	for i, n := range resp.Nodes {
		var meta []string
		if n.LastRev != "" {
			meta = append(meta, shortRev(n.LastRev))
		}
		if n.LastDeployAt != nil {
			meta = append(meta, n.LastDeployAt.Local().Format("Jan 02 15:04"))
		}
		if n.CurrentSystem != "" {
			meta = append(meta, shortStoreName(n.CurrentSystem))
		} else if n.Error != "" {
			meta = append(meta, styleErrDim.Render(cleanError(n.Error)))
		}

		healthPad := strings.Repeat(" ", max(0, healthW-lipgloss.Width(badges[i])))
		tail := styleDim.Render(strings.Join(meta, "  "))
		if n.CurrentSystem == "" && n.Error != "" {
			// Keep error styling without wrapping in styleDim.
			tail = strings.Join(meta, "  ")
		}

		line := fmt.Sprintf("%s  %s  %s  %s%s  %s",
			styleBold.Render(fmt.Sprintf("%-*s", nameW, n.Node)),
			fmt.Sprintf("%-*s", sysW, n.System),
			styleDim.Render(fmt.Sprintf("%-*s", roleW, n.Role)),
			badges[i], healthPad,
			tail,
		)
		writeWrapped(out, line, width, "  ")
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

// renderPackageDiff prints a compact, nh/nvd-inspired indented package change list.
func renderPackageDiff(out io.Writer, d *protocol.ClosureDiff, width int) {
	const maxItems = 12
	shown := 0
	total := len(d.Updated) + len(d.Added) + len(d.Removed)
	if total == 0 {
		return
	}

	for _, u := range d.Updated {
		if shown >= maxItems {
			break
		}
		line := fmt.Sprintf("  %s %s %s %s %s",
			styleWarn.Render("~"),
			u.Name,
			styleDim.Render(u.OldVersion),
			styleDim.Render("→"),
			styleOK.Render(u.NewVersion),
		)
		writeWrapped(out, line, width, "    ")
		shown++
	}
	for _, a := range d.Added {
		if shown >= maxItems {
			break
		}
		ver := ""
		if a.NewVersion != "" {
			ver = " " + styleDim.Render(a.NewVersion)
		}
		line := fmt.Sprintf("  %s %s%s", styleOK.Render("+"), a.Name, ver)
		writeWrapped(out, line, width, "    ")
		shown++
	}
	for _, r := range d.Removed {
		if shown >= maxItems {
			break
		}
		ver := ""
		if r.OldVersion != "" {
			ver = " " + styleDim.Render(r.OldVersion)
		}
		line := fmt.Sprintf("  %s %s%s", styleErrDim.Render("-"), r.Name, ver)
		writeWrapped(out, line, width, "    ")
		shown++
	}
	if total > shown {
		_, _ = fmt.Fprintln(out, styleDim.Render(fmt.Sprintf("  … +%d more package changes", total-shown)))
	}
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

func renderStatusBadge(ok bool, pending *protocol.PendingState) string {
	if !ok {
		return styleErr.Render("● unreachable")
	}
	if pending != nil {
		return styleWarn.Render("◐ " + string(pending.Status))
	}
	return styleOK.Render("● ok")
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
