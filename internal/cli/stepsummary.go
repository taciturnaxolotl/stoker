package cli

import (
	"cmp"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

const (
	// stepSummaryOpenRows is the most package changes a host may have before its diff starts folded.
	stepSummaryOpenRows = 40
	// stepSummaryMaxBuilds caps the builds listed per host, slowest first.
	stepSummaryMaxBuilds = 10
)

// writeStepSummary appends a Markdown deploy report to the GitHub job summary page.
func (u *deployUI) writeStepSummary() {
	path := os.Getenv("GITHUB_STEP_SUMMARY")
	if path == "" || (len(u.order) == 0 && u.deployErr == "") {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(u.formatStepSummary())
}

func (u *deployUI) formatStepSummary() string {
	var b strings.Builder
	b.WriteString("### stoker deploy")
	if u.rev != "" {
		fmt.Fprintf(&b, " `%s`", u.rev)
	}
	b.WriteString("\n\n")
	if summary := u.formatFinalSummaryLocked(); summary != "" {
		b.WriteString(ansi.Strip(summary) + "\n\n")
	}
	if u.warning != "" {
		fmt.Fprintf(&b, "> [!WARNING]\n> %s\n\n", u.warning)
	}
	if u.deployErr != "" {
		b.WriteString(mdFence(u.deployErr) + "\n")
	}
	if len(u.order) == 0 {
		return b.String()
	}

	b.WriteString("| host | result | time | packages | paths | size |\n|---|---|---|---|---|---|\n")
	for _, name := range u.order {
		np := u.nodes[name]
		o := outcomeOf(np)
		packages, paths, size := "", "", ""
		if np.diff != nil {
			packages = firstNonEmpty(ansi.Strip(formatDiffCounts(np.diff)), "config only")
			paths, size = stepSummaryTotals(np.diff)
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n",
			name, strings.TrimSpace(o.icon+" "+o.word), nodeDuration(np), packages, paths, size)
	}
	for _, name := range u.order {
		b.WriteString(formatStepSummaryNode(u.nodes[name]))
	}
	return b.String()
}

// stepSummaryTotals condenses the closure's PATHS and SIZE lines into table cells.
func stepSummaryTotals(d *protocol.ClosureDiff) (paths, size string) {
	if d.FromPaths > 0 || d.ToPaths > 0 {
		paths = fmt.Sprintf("%d (+%d, -%d)", d.ToPaths, d.AddedPaths, d.RemovedPaths)
	}
	if d.FromBytes > 0 || d.ToBytes > 0 {
		size = fmt.Sprintf("%s (%s)", formatBytes(d.ToBytes), formatSignedBytes(d.ToBytes-d.FromBytes))
	}
	return paths, size
}

// formatStepSummaryNode is one host's error, package changes and builds, or ""
// when the table row already says everything.
func formatStepSummaryNode(np *nodeProgress) string {
	var b strings.Builder
	if np.err != "" {
		b.WriteString("\n" + mdFence(np.err))
	}
	if d := np.diff; d != nil {
		if n := len(d.Updated) + len(d.Added) + len(d.Removed); n > 0 {
			open := ""
			if n <= stepSummaryOpenRows {
				open = " open"
			}
			fmt.Fprintf(&b, "\n<details%s><summary>package changes (%s)</summary>\n\n%s\n</details>\n",
				open, ansi.Strip(formatDiffCounts(d)), mdFence(strings.Join(formatDiffLines(d, 0, ""), "\n")))
		}
	}
	b.WriteString(formatStepSummaryBuilds(np))
	if b.Len() == 0 {
		return ""
	}
	return "\n#### " + np.name + "\n" + b.String()
}

// formatStepSummaryBuilds lists failed builds and those that took a second or
// more; the rest are mostly generated config files, so they are only counted.
func formatStepSummaryBuilds(np *nodeProgress) string {
	var shown []protocol.ActiveBuild
	total := 0
	for _, a := range np.drvs {
		if a.Status == "" {
			continue
		}
		total++
		if a.Status == "failed" || a.ElapsedMS >= time.Second.Milliseconds() {
			shown = append(shown, a)
		}
	}
	if len(shown) == 0 {
		return ""
	}
	slices.SortFunc(shown, func(x, y protocol.ActiveBuild) int {
		return cmp.Or(
			cmp.Compare(boolCount(y.Status == "failed"), boolCount(x.Status == "failed")),
			cmp.Compare(y.ElapsedMS, x.ElapsedMS),
			cmp.Compare(x.Name, y.Name),
		)
	})
	shown = shown[:min(len(shown), stepSummaryMaxBuilds)]

	lines := make([]string, 0, len(shown)+1)
	for _, a := range shown {
		lines = append(lines, formatActivity(a, time.Duration(a.ElapsedMS)*time.Millisecond))
	}
	if rest := total - len(shown); rest > 0 {
		lines = append(lines, fmt.Sprintf("… and %d more", rest))
	}
	return fmt.Sprintf("\n<details><summary>builds (%d)</summary>\n\n%s\n</details>\n", total, mdFence(strings.Join(lines, "\n")))
}

// mdFence wraps terminal output in a code block that backticks in it cannot close.
func mdFence(s string) string {
	s = strings.TrimSpace(ansi.Strip(s))
	fence := "```"
	for strings.Contains(s, fence) {
		fence += "`"
	}
	return fence + "\n" + s + "\n" + fence + "\n"
}
