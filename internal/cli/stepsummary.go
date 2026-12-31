package cli

import (
	"cmp"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

// stepSummaryInline is the most package changes named in the table; more are counted there and listed in a fold.
const stepSummaryInline = 3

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
	if u.warning != "" {
		b.WriteString(u.warning + "\n\n")
	}
	if u.deployErr != "" {
		b.WriteString(mdFence(u.deployErr) + "\n")
	}
	if len(u.order) == 0 {
		return b.String()
	}
	b.WriteString("| status | host | commits | changes |\n|---|---|---|---|\n")
	for _, name := range u.order {
		np := u.nodes[name]
		word := outcomeOf(np).word
		status := mdCode(strings.ToUpper(word[:1]) + word[1:])
		if d := nodeDuration(np); d != "" {
			status += " in " + mdCode(d)
		}
		commits, changes := "", ""
		if np.status == "ok" {
			commits, changes = nowrap(mdCommits(np.prevRev, u.rev)), mdChanges(np.diff)
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", nowrap(status), mdCode(name), commits, changes)
	}
	for _, name := range u.order {
		np := u.nodes[name]
		if np.err != "" {
			fmt.Fprintf(&b, "\n%s\n\n%s", mdCode(name), mdFence(np.err))
		}
		if packageChanges(np.diff) > stepSummaryInline {
			fmt.Fprintf(&b, "\n<details><summary>%s packages</summary>\n\n%s\n</details>\n",
				name, mdPackageTable(np.diff))
		}
	}
	return b.String()
}

func packageChanges(d *protocol.ClosureDiff) int {
	if d == nil {
		return 0
	}
	return len(d.Updated) + len(d.Added) + len(d.Removed)
}

// mdChanges names a few package changes, or counts them.
func mdChanges(d *protocol.ClosureDiff) string {
	switch n := packageChanges(d); {
	case d == nil:
		return ""
	case n == 0:
		return "config only"
	case n > stepSummaryInline:
		return fmt.Sprintf("%d packages", n)
	}
	var parts []string
	for _, pc := range slices.Concat(d.Updated, d.Added, d.Removed) {
		parts = append(parts, mdCode(pc.Name)+" "+mdChange(pc))
	}
	return strings.Join(parts, ", ")
}

func mdPackageTable(d *protocol.ClosureDiff) string {
	var b strings.Builder
	b.WriteString("| package | change | size |\n|---|---|---|\n")
	for _, pc := range slices.Concat(d.Updated, d.Added, d.Removed) {
		size := ""
		if pc.SizeDelta > dixSizeNoise || pc.SizeDelta < -dixSizeNoise {
			size = nowrap(formatSignedBytes(pc.SizeDelta))
		}
		fmt.Fprintf(&b, "| %s | %s | %s |\n", mdCode(pc.Name), mdChange(pc), size)
	}
	return b.String()
}

// mdChange is a package's old and new versions, or what else happened to it.
func mdChange(pc protocol.PackageChange) string {
	from, to := formatDixVersions(pc.Versions, false)
	from, to = ansi.Strip(from), ansi.Strip(to)
	switch {
	case from == "" && to == "" && pc.Status != "added" && pc.Status != "removed":
		return "rebuilt"
	case from == "":
		return strings.TrimSpace("added " + mdCode(to))
	case to == "":
		return strings.TrimSpace("removed " + mdCode(from))
	}
	return mdCode(from) + " → " + mdCode(to)
}

func mdCommits(from, to string) string {
	if to == "" {
		return ""
	}
	repo := os.Getenv("GITHUB_REPOSITORY")
	base := cmp.Or(os.Getenv("GITHUB_SERVER_URL"), "https://github.com") + "/" + repo
	commit := func(rev string) string {
		if repo == "" {
			return mdCode(rev7(rev))
		}
		return fmt.Sprintf("[%s](%s/commit/%s)", mdCode(rev7(rev)), base, rev)
	}
	if from == "" || rev7(from) == rev7(to) {
		return commit(to)
	}
	out := commit(from) + " → " + commit(to)
	if repo != "" {
		out += fmt.Sprintf(" ([diff](%s/compare/%s...%s))", base, from, to)
	}
	return out
}

// rev7 is a commit as GitHub abbreviates it.
func rev7(rev string) string { return rev[:min(len(rev), 7)] }

// nowrap keeps a table cell on one line.
func nowrap(s string) string { return strings.ReplaceAll(s, " ", "&nbsp;") }

func mdCode(s string) string {
	if s == "" {
		return ""
	}
	return "`" + s + "`"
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
