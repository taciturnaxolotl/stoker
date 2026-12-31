package cli

import (
	"fmt"
	"io"
	"strings"

	"charm.land/lipgloss/v2"

	"tangled.org/dunkirk.sh/stoker/internal/nix"
	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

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
		lines = append(lines, indent+styleBold.Render(g.title)+" "+styleDim.Render(fmt.Sprintf("(%d)", len(g.items))))
		for _, pc := range g.items {
			lines = append(lines, wrapLines(indent+formatDixRow(pc), width, contIndent)...)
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

func formatDixRow(pc protocol.PackageChange) string {
	name := pc.Name
	if pc.Selection == "unselected" || pc.Selection == "newly_unselected" {
		name = styleDim.Render(name)
	}
	row := "[" + dixStatus(pc) + dixSelection(pc.Selection) + "] " + name + " "

	versions := pc.Versions
	if versions == nil && (pc.OldVersion != "" || pc.NewVersion != "") {
		versions = []protocol.VersionDiff{{Old: pc.OldVersion, New: pc.NewVersion, OldCount: boolCount(pc.OldVersion != ""), NewCount: boolCount(pc.NewVersion != "")}}
	}
	// Added/removed rows already say which side the versions are on; changed rows mark one-sided ones.
	oldStr, newStr := formatDixVersions(versions, pc.Status != "added" && pc.Status != "removed")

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
	case size != "":
		return row + size
	default:
		return strings.TrimRight(row, " ")
	}
}

func boolCount(b bool) int {
	if b {
		return 1
	}
	return 0
}

func formatDixVersions(diffs []protocol.VersionDiff, markOneSided bool) (string, string) {
	oneSided := func(v string, n int, sign string, st lipgloss.Style) string {
		s := dixVersion(v, st) + dixAmount(n, st)
		if markOneSided && v != "" {
			s = st.Render(sign) + s
		}
		return strings.TrimSpace(s)
	}
	var olds, news []string
	for _, d := range diffs {
		switch {
		case d.OldCount == 0:
			if s := oneSided(d.New, d.NewCount, "+", dixGreen); s != "" {
				news = append(news, s)
			}
		case d.NewCount == 0:
			if s := oneSided(d.Old, d.OldCount, "-", dixRed); s != "" {
				olds = append(olds, s)
			}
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
	return strings.Join(olds, ", "), strings.Join(news, ", ")
}

func dixVersion(v string, st lipgloss.Style) string {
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

// formatClosureMetrics renders dix's PATHS and SIZE totals, one per line.
func formatClosureMetrics(d *protocol.ClosureDiff, indent string) []string {
	var parts []string
	if d.FromPaths > 0 || d.ToPaths > 0 {
		parts = append(parts, fmt.Sprintf("%s: %s -> %s (%s, %s)",
			styleBold.Render("PATHS"),
			dixRed.Render(fmt.Sprint(d.FromPaths)),
			dixGreen.Render(fmt.Sprint(d.ToPaths)),
			dixGreen.Render(fmt.Sprintf("+%d", d.AddedPaths)),
			dixRed.Render(fmt.Sprintf("-%d", d.RemovedPaths)),
		))
	}
	if d.FromBytes > 0 || d.ToBytes > 0 {
		delta := d.ToBytes - d.FromBytes
		deltaStr := formatBytes(0)
		switch {
		case delta > 0:
			deltaStr = "+" + dixGreen.Render(formatBytes(delta))
		case delta < 0:
			deltaStr = dixRed.Render(formatSignedBytes(delta))
		}
		parts = append(parts, fmt.Sprintf("%s: %s -> %s (%s)",
			styleBold.Render("SIZE"),
			dixRed.Render(formatBytes(d.FromBytes)),
			dixGreen.Render(formatBytes(d.ToBytes)),
			deltaStr,
		))
	}
	for i := range parts {
		parts[i] = indent + parts[i]
	}
	return parts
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
