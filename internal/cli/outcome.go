package cli

import (
	"strings"

	"charm.land/lipgloss/v2"
)

// outcome is how a node's final status reads in headers, tallies, summaries and CI annotations.
type outcome struct {
	icon, state, word string
	style             lipgloss.Style
	annotation        string // GitHub Actions level: "", "warning" or "error"
}

var outcomes = map[string]outcome{
	"ok":      {icon: glyphDone, state: "done", word: "deployed", style: styleOK},
	"skipped": {icon: "·", state: "unchanged", word: "unchanged", style: styleDim},
	"dry_run": {icon: "○", state: "dry-run", word: "would deploy", style: styleWarn},
	"offline": {icon: glyphWarn, state: "offline", word: "offline", style: styleWarn, annotation: "warning"},
}

// summaryOrder lists summary buckets; every failing status counts as "failed".
var summaryOrder = []string{"deployed", "would deploy", "unchanged", "offline", "canceled", "failed"}

func outcomeOf(np *nodeProgress) outcome {
	if !np.finished {
		return outcome{word: "canceled", style: styleWarn}
	}
	if o, ok := outcomes[np.status]; ok {
		return o
	}
	status := firstNonEmpty(np.status, "failed")
	return outcome{icon: glyphWarn, state: status, word: strings.ReplaceAll(status, "_", " "), style: styleErr, annotation: "error"}
}

func (o outcome) failed() bool { return o.annotation == "error" }

func (o outcome) summaryKey() string {
	if o.failed() {
		return "failed"
	}
	return o.word
}
