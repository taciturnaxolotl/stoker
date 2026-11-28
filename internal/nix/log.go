package nix

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
)

// Nix internal-json activity and result type codes (from nix/src/libutil/logging.hh).
const (
	actBuild      = 105
	actCopyPath   = 106
	actSubstitute = 109

	resBuildLogLine = 101
	resSetPhase     = 104
	resProgress     = 105
)

type internalLogEvent struct {
	Action string            `json:"action"`
	ID     int64             `json:"id"`
	Type   int               `json:"type"`
	Level  int               `json:"level"`
	Text   string            `json:"text"`
	Msg    string            `json:"msg"`
	Fields []json.RawMessage `json:"fields"`
}

// LogTracker turns `nix --log-format internal-json` stderr lines into compact,
// nom-style progress summaries without requiring nix-output-monitor on the host.
type LogTracker struct {
	builds   map[int64]*buildActivity
	fetches  map[int64]string
	builtCnt int

	buildDone, buildExpected int64
	fetchDone, fetchExpected int64
}

type buildActivity struct {
	name  string
	phase string
}

func NewLogTracker() *LogTracker {
	return &LogTracker{
		builds:  make(map[int64]*buildActivity),
		fetches: make(map[int64]string),
	}
}

func (t *LogTracker) BuiltCount() int { return t.builtCnt }

// ParseLine consumes one stderr line from `nix build --log-format internal-json`
// and returns a human-readable progress line if the UI should update.
func (t *LogTracker) ParseLine(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "@nix ") {
		if trimmed == "" || isNoisyGitLine(trimmed) {
			return "", false
		}
		if strings.HasPrefix(trimmed, "building '/nix/store/") {
			return "building " + extractDrvName(nil, trimmed), true
		}
		return trimmed, true
	}

	var ev internalLogEvent
	if err := json.Unmarshal([]byte(trimmed[5:]), &ev); err != nil {
		return "", false
	}

	switch ev.Action {
	case "start":
		switch ev.Type {
		case actBuild:
			name := extractDrvName(ev.Fields, ev.Text)
			t.builds[ev.ID] = &buildActivity{name: name}
			t.builtCnt++
			return t.formatProgress("building " + name), true
		case actSubstitute, actCopyPath:
			name := extractStoreLabel(ev.Fields, ev.Text)
			if name != "" {
				t.fetches[ev.ID] = name
				return t.formatProgress("fetching " + name), true
			}
		}

	case "stop":
		delete(t.builds, ev.ID)
		delete(t.fetches, ev.ID)

	case "result":
		switch ev.Type {
		case resSetPhase:
			if act, ok := t.builds[ev.ID]; ok && len(ev.Fields) >= 1 {
				var phase string
				if json.Unmarshal(ev.Fields[0], &phase) == nil && phase != "" {
					act.phase = phase
					return t.formatProgress(fmt.Sprintf("building %s (%s)", act.name, phase)), true
				}
			}
		case resProgress:
			// fields: [done, expected, running, failed]
			if len(ev.Fields) >= 2 {
				var done, expected int64
				_ = json.Unmarshal(ev.Fields[0], &done)
				_ = json.Unmarshal(ev.Fields[1], &expected)
				if _, isBuild := t.builds[ev.ID]; isBuild {
					t.buildDone, t.buildExpected = done, expected
				} else if _, isFetch := t.fetches[ev.ID]; isFetch {
					t.fetchDone, t.fetchExpected = done, expected
				}
			}
		case resBuildLogLine:
			// Suppress noisy compiler stdout unless it looks like an error;
			// Nix prints the full error tail via action="msg" on failure.
			return "", false
		}

	case "msg":
		if ev.Level <= 1 && ev.Msg != "" {
			first, _, _ := strings.Cut(strings.TrimSpace(ev.Msg), "\n")
			if first != "" && !isNoisyGitLine(first) {
				return first, true
			}
		}
	}
	return "", false
}

func isNoisyGitLine(s string) bool {
	return strings.HasPrefix(s, "remote:") ||
		strings.HasPrefix(s, "From ") ||
		strings.HasPrefix(s, "* branch") ||
		strings.HasPrefix(s, "* [new") ||
		strings.HasPrefix(s, "warning: redirecting to ")
}

func (t *LogTracker) formatProgress(detail string) string {
	var stats []string
	if t.fetchExpected > 0 {
		stats = append(stats, fmt.Sprintf("↓ %d/%d", t.fetchDone, t.fetchExpected))
	}
	if t.buildExpected > 0 {
		stats = append(stats, fmt.Sprintf("↑ %d/%d", t.buildDone, t.buildExpected))
	} else if t.builtCnt > 0 {
		stats = append(stats, fmt.Sprintf("↑ %d", t.builtCnt))
	}
	if len(stats) == 0 {
		return detail
	}
	return strings.Join(stats, " ") + "  " + detail
}

func extractDrvName(fields []json.RawMessage, fallback string) string {
	if len(fields) > 0 {
		var p string
		if json.Unmarshal(fields[0], &p) == nil && p != "" {
			return shortDrvLabel(p)
		}
	}
	if i := strings.Index(fallback, "/nix/store/"); i >= 0 {
		rest := fallback[i:]
		if j := strings.IndexAny(rest, "'\" "); j > 0 {
			rest = rest[:j]
		}
		return shortDrvLabel(rest)
	}
	return strings.TrimSpace(fallback)
}

func extractStoreLabel(fields []json.RawMessage, fallback string) string {
	if len(fields) > 0 {
		var p string
		if json.Unmarshal(fields[0], &p) == nil && strings.HasPrefix(p, "/nix/store/") {
			return shortDrvLabel(p)
		}
	}
	if i := strings.Index(fallback, "/nix/store/"); i >= 0 {
		rest := fallback[i:]
		if j := strings.IndexAny(rest, "'\" "); j > 0 {
			rest = rest[:j]
		}
		return shortDrvLabel(rest)
	}
	return ""
}

func shortDrvLabel(p string) string {
	base := filepath.Base(p)
	if len(base) > 33 && base[32] == '-' {
		base = base[33:]
	}
	return strings.TrimSuffix(base, ".drv")
}
