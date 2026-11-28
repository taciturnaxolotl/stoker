package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/table"
	"github.com/charmbracelet/colorprofile"

	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

// ANSI 0-15 only, so the terminal theme picks the exact shades.
var (
	styleOK     = lipgloss.NewStyle().Foreground(lipgloss.Color("2"))
	styleErr    = lipgloss.NewStyle().Foreground(lipgloss.Color("1")).Bold(true)
	styleWarn   = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))
	styleAccent = lipgloss.NewStyle().Foreground(lipgloss.Color("6")).Bold(true)
	styleDim    = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	styleHeader = lipgloss.NewStyle().Foreground(lipgloss.Color("8")).Bold(true)
	styleNode   = lipgloss.NewStyle().Foreground(lipgloss.Color("5")).Bold(true)
	stylePhase  = lipgloss.NewStyle().Foreground(lipgloss.Color("4"))
	styleBold   = lipgloss.NewStyle().Bold(true)
	styleBorder = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
)

func termWriter(w io.Writer) io.Writer {
	return colorprofile.NewWriter(w, os.Environ())
}

func renderTable(out io.Writer, headers []string, rows [][]string) {
	t := table.New().
		Border(lipgloss.NormalBorder()).
		BorderTop(false).
		BorderBottom(false).
		BorderLeft(false).
		BorderRight(false).
		BorderColumn(false).
		BorderHeader(true).
		BorderStyle(styleBorder).
		StyleFunc(func(row, _ int) lipgloss.Style {
			if row == table.HeaderRow {
				return styleHeader.PaddingRight(2)
			}
			return lipgloss.NewStyle().PaddingRight(2)
		}).
		Headers(headers...).
		Rows(rows...)

	_, _ = fmt.Fprintln(out, t.Render())
}

func renderEvent(out io.Writer, ev protocol.Event) {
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
		_, _ = fmt.Fprintf(out, "%s %s %s %s%s\n", ts, target, phase, styleErr.Render("ERROR: "+ev.Error), dur)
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

func renderDiff(out io.Writer, resp *protocol.DiffResponse) {
	_, _ = fmt.Fprintf(out, "%s %s\n\n", styleHeader.Render("Revision:"), styleAccent.Render(resp.Rev))
	rows := make([][]string, 0, len(resp.Nodes))
	for _, n := range resp.Nodes {
		var status, details string
		switch {
		case n.Error != "":
			status = styleErr.Render("✗ error")
			details = n.Error
		case n.Changed:
			status = styleWarn.Render("● changed")
			details = storeBase(n.TargetPath)
			if n.Diff != nil && n.Diff.Summary != "" {
				details = n.Diff.Summary
			}
		default:
			status = styleDim.Render("· unchanged")
			details = styleDim.Render(storeBase(n.TargetPath))
		}
		rows = append(rows, []string{styleBold.Render(n.Node), n.Platform, status, details})
	}
	renderTable(out, []string{"NODE", "PLATFORM", "STATUS", "DETAILS"}, rows)
}

func renderStatus(out io.Writer, resp *protocol.FleetStatusResponse) {
	rows := make([][]string, 0, len(resp.Nodes))
	for _, n := range resp.Nodes {
		lastDeploy := styleDim.Render("-")
		if n.LastDeployAt != nil {
			lastDeploy = n.LastDeployAt.Local().Format("2006-01-02 15:04")
		}
		sysPath := styleDim.Render(storeBase(n.CurrentSystem))
		if n.CurrentSystem == "" && n.Error != "" {
			sysPath = styleErr.Render(n.Error)
		}
		rows = append(rows, []string{
			styleBold.Render(n.Node),
			n.System,
			n.Role,
			renderStatusBadge(n.Reachable, n.Pending),
			shortRev(n.LastRev),
			lastDeploy,
			sysPath,
		})
	}
	renderTable(out, []string{"NODE", "SYSTEM", "ROLE", "HEALTH", "REV", "LAST DEPLOY", "SYSTEM PATH"}, rows)
}

func renderRollback(out io.Writer, resp *protocol.RollbackResponse) {
	rows := make([][]string, 0, len(resp.Results))
	for _, r := range resp.Results {
		if r.Error != "" {
			rows = append(rows, []string{styleBold.Render(r.Node), styleErr.Render("✗ failed"), r.Error})
		} else {
			rows = append(rows, []string{styleBold.Render(r.Node), styleWarn.Render("↺ " + r.Status), storeBase(r.PreviousPath)})
		}
	}
	renderTable(out, []string{"NODE", "STATUS", "TARGET"}, rows)
}

func renderHistory(out io.Writer, entries []protocol.HistoryEntry) {
	rows := make([][]string, 0, len(entries))
	for _, e := range entries {
		summary := e.Error
		if summary == "" && e.Diff != nil {
			summary = e.Diff.Summary
		}
		rows = append(rows, []string{
			styleDim.Render(e.Timestamp.Local().Format("2006-01-02 15:04:05")),
			styleBold.Render(e.Node),
			shortRev(e.Rev),
			renderHistoryStatus(e.Status),
			formatDuration(e.DurationMS),
			summary,
		})
	}
	renderTable(out, []string{"TIME", "NODE", "REV", "STATUS", "DURATION", "SUMMARY"}, rows)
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

func shortRev(rev string) string {
	if rev == "" {
		return styleDim.Render("-")
	}
	if len(rev) > 10 {
		return rev[:10]
	}
	return rev
}

func storeBase(p string) string {
	if p == "" {
		return "-"
	}
	return filepath.Base(p)
}

func formatDuration(ms int64) string {
	return fmt.Sprintf("%.1fs", float64(ms)/1000.0)
}
