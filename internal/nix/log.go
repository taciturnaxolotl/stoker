package nix

import (
	"cmp"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

// Nix internal-json activity and result type codes (from nix/src/libutil/logging.hh).
const (
	actCopyPaths  = 103
	actBuilds     = 104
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

// BuildProgress is emitted by CLIRunner.Build for each meaningful Nix log update.
type BuildProgress struct {
	Line   string
	Active *[]protocol.ActiveBuild
	Stats  *protocol.BuildStats
}

// LogTracker turns `nix --log-format internal-json` stderr lines into compact,
// nom-style progress summaries without requiring nix-output-monitor on the host.
type LogTracker struct {
	builds   map[int64]*buildActivity
	fetches  map[int64]string
	builtCnt int

	buildsActID    int64
	copyPathsActID int64

	buildDone, buildExpected, buildRunning int64
	fetchDone, fetchExpected               int64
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

// Active returns a deterministic snapshot of currently running Nix builds and fetches.
func (t *LogTracker) Active() []protocol.ActiveBuild {
	out := make([]protocol.ActiveBuild, 0, len(t.builds)+len(t.fetches))
	for _, b := range t.builds {
		out = append(out, protocol.ActiveBuild{Kind: "build", Name: b.name, Phase: b.phase})
	}
	for _, name := range t.fetches {
		out = append(out, protocol.ActiveBuild{Kind: "fetch", Name: name})
	}
	slices.SortFunc(out, func(a, b protocol.ActiveBuild) int {
		if a.Kind != b.Kind {
			if a.Kind == "build" {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

// Stats returns the current build/fetch counter snapshot.
func (t *LogTracker) Stats() *protocol.BuildStats {
	running := t.buildRunning
	if int64(len(t.builds)) > running {
		running = int64(len(t.builds))
	}
	expected := max(t.buildExpected, t.buildDone+running)
	if expected == 0 && t.fetchExpected == 0 && t.builtCnt == 0 {
		return nil
	}
	return &protocol.BuildStats{
		Running:       running,
		Done:          t.buildDone,
		Expected:      expected,
		FetchDone:     t.fetchDone,
		FetchExpected: t.fetchExpected,
	}
}

// ParseEvent consumes one stderr line and returns a BuildProgress update if the UI should refresh.
func (t *LogTracker) ParseEvent(line string) (BuildProgress, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "@nix ") {
		if trimmed == "" || isNoisyGitLine(trimmed) {
			return BuildProgress{}, false
		}
		if strings.HasPrefix(trimmed, "building '/nix/store/") {
			return BuildProgress{Line: "building " + extractDrvName(nil, trimmed)}, true
		}
		return BuildProgress{Line: trimmed}, true
	}

	var ev internalLogEvent
	if err := json.Unmarshal([]byte(trimmed[5:]), &ev); err != nil {
		return BuildProgress{}, false
	}

	snap := func() *[]protocol.ActiveBuild {
		s := t.Active()
		return &s
	}

	switch ev.Action {
	case "start":
		switch ev.Type {
		case actBuilds:
			t.buildsActID = ev.ID
		case actCopyPaths:
			t.copyPathsActID = ev.ID
		case actBuild:
			name := extractDrvName(ev.Fields, ev.Text)
			t.builds[ev.ID] = &buildActivity{name: name}
			t.builtCnt++
			return BuildProgress{Line: t.formatProgress("building " + name), Active: snap(), Stats: t.Stats()}, true
		case actSubstitute, actCopyPath:
			name := extractStoreLabel(ev.Fields, ev.Text)
			if name != "" {
				t.fetches[ev.ID] = name
				return BuildProgress{Line: t.formatProgress("fetching " + name), Active: snap(), Stats: t.Stats()}, true
			}
		}

	case "stop":
		_, wasBuild := t.builds[ev.ID]
		_, wasFetch := t.fetches[ev.ID]
		delete(t.builds, ev.ID)
		delete(t.fetches, ev.ID)
		if wasBuild || wasFetch {
			return BuildProgress{Line: t.formatProgress(""), Active: snap(), Stats: t.Stats()}, true
		}

	case "result":
		switch ev.Type {
		case resSetPhase:
			if act, ok := t.builds[ev.ID]; ok && len(ev.Fields) >= 1 {
				var phase string
				if json.Unmarshal(ev.Fields[0], &phase) == nil && phase != "" {
					act.phase = phase
					return BuildProgress{Line: t.formatProgress(fmt.Sprintf("building %s (%s)", act.name, phase)), Active: snap(), Stats: t.Stats()}, true
				}
			}
		case resProgress:
			if len(ev.Fields) >= 2 {
				var done, expected, running int64
				_ = json.Unmarshal(ev.Fields[0], &done)
				_ = json.Unmarshal(ev.Fields[1], &expected)
				if len(ev.Fields) >= 3 {
					_ = json.Unmarshal(ev.Fields[2], &running)
				}
				switch ev.ID {
				case t.buildsActID:
					t.buildDone, t.buildExpected, t.buildRunning = done, expected, running
					return BuildProgress{Stats: t.Stats()}, true
				case t.copyPathsActID:
					t.fetchDone, t.fetchExpected = done, expected
					return BuildProgress{Stats: t.Stats()}, true
				}
			}
		case resBuildLogLine:
			return BuildProgress{}, false
		}

	case "msg":
		if ev.Level <= 1 && ev.Msg != "" {
			first, _, _ := strings.Cut(strings.TrimSpace(ev.Msg), "\n")
			if first != "" && !isNoisyGitLine(first) {
				return BuildProgress{Line: first}, true
			}
		}
	}
	return BuildProgress{}, false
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
	if detail == "" {
		return strings.Join(stats, " ")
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
