package nix

import (
	"cmp"
	"encoding/json"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

// Nix internal-json activity and result type codes (nix/src/libutil/include/nix/util/logging.hh).
const (
	actCopyPath   = 100
	actCopyPaths  = 103
	actBuilds     = 104
	actBuild      = 105
	actSubstitute = 108

	resBuildLogLine     = 101
	resPostBuildLogLine = 107
	resSetPhase         = 104
	resProgress         = 105
)

// recentFinished caps how many finished builds/transfers ride along in each snapshot.
const recentFinished = 3

// progressThrottle limits how often byte-level transfer progress produces an update.
const progressThrottle = 250 * time.Millisecond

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
	Graph  *protocol.BuildGraph
	Log    *protocol.BuildLog
}

// LogTracker turns `nix --log-format internal-json` stderr lines into nom-style
// activity snapshots without requiring nix-output-monitor on the host.
type LogTracker struct {
	now      func() time.Time
	acts     map[int64]*activity
	finished []protocol.ActiveBuild // newest last
	builtCnt int
	lastEmit time.Time

	times   *BuildTimes
	stopped map[string]time.Duration // build durations pending CommitTimes

	// Derivations announced in "these N derivations will be built:" blocks.
	readDrv      func(string) ([]byte, error)
	planned      []string
	plannedSet   map[string]bool
	collecting   bool
	graphPending bool

	buildsActID    int64
	copyPathsActID int64

	buildDone, buildExpected, buildRunning, buildFailed int64
	fetchDone, fetchExpected                            int64
	fetchesFinished                                     int64
}

type activity struct {
	kind      string
	name      string
	drv       string
	estimate  time.Duration
	phase     string
	host      string
	started   time.Time
	bytesDone int64
	bytesExp  int64
}

func NewLogTracker() *LogTracker {
	return &LogTracker{now: time.Now, acts: make(map[int64]*activity), readDrv: defaultReadDrv, plannedSet: map[string]bool{}}
}

// WithBuildTimes attaches build history for estimates and records durations into it.
func (t *LogTracker) WithBuildTimes(bt *BuildTimes) *LogTracker {
	t.times = bt
	return t
}

func (t *LogTracker) BuiltCount() int { return t.builtCnt }

// Active returns running builds (oldest first), then running transfers, then
// the most recently finished or failed activities.
func (t *LogTracker) Active() []protocol.ActiveBuild {
	now := t.now()
	running := make([]*activity, 0, len(t.acts))
	for _, a := range t.acts {
		running = append(running, a)
	}
	slices.SortFunc(running, func(a, b *activity) int {
		if a.kind != b.kind {
			if a.kind == "build" {
				return -1
			}
			if b.kind == "build" {
				return 1
			}
		}
		return cmp.Or(a.started.Compare(b.started), cmp.Compare(a.name, b.name))
	})
	out := make([]protocol.ActiveBuild, 0, len(running)+len(t.finished))
	for _, a := range running {
		out = append(out, protocol.ActiveBuild{
			Kind:       a.kind,
			Name:       a.name,
			Drv:        a.drv,
			Phase:      a.phase,
			Host:       a.host,
			ElapsedMS:  now.Sub(a.started).Milliseconds(),
			EstimateMS: a.estimate.Milliseconds(),
			BytesDone:  a.bytesDone,
			BytesExp:   a.bytesExp,
		})
	}
	for _, f := range slices.Backward(t.finished) {
		out = append(out, f)
	}
	return out
}

// Stats returns the current build/fetch counter snapshot.
func (t *LogTracker) Stats() *protocol.BuildStats {
	var runningBuilds, runningFetches int64
	for _, a := range t.acts {
		if a.kind == "build" {
			runningBuilds++
		} else {
			runningFetches++
		}
	}
	running := max(t.buildRunning, runningBuilds)
	expected := max(t.buildExpected, t.buildDone+running+t.buildFailed)
	fetchDone := max(t.fetchDone, t.fetchesFinished)
	fetchExpected := max(t.fetchExpected, fetchDone+runningFetches)
	if expected == 0 && fetchExpected == 0 && t.builtCnt == 0 {
		return nil
	}
	return &protocol.BuildStats{
		Running:       running,
		Done:          t.buildDone,
		Expected:      expected,
		Failed:        t.buildFailed,
		FetchRunning:  runningFetches,
		FetchDone:     fetchDone,
		FetchExpected: fetchExpected,
	}
}

func (t *LogTracker) update(line string) (BuildProgress, bool) {
	t.lastEmit = t.now()
	s := t.Active()
	return BuildProgress{Line: line, Active: &s, Stats: t.Stats(), Graph: t.takeGraph()}, true
}

// takeGraph returns the dependency graph once after new planned derivations
// were announced, so it rides along on the next update instead of every one.
func (t *LogTracker) takeGraph() *protocol.BuildGraph {
	if !t.graphPending {
		return nil
	}
	t.graphPending = false
	return buildGraph(t.planned, t.readDrv)
}

// collectPlanned handles Nix's pre-build listing: a header message followed by
// one message per indented store path. It reports whether msg was consumed.
func (t *LogTracker) collectPlanned(msg string) bool {
	plain := strings.TrimSpace(ansiRe.ReplaceAllString(msg, ""))
	switch {
	case strings.HasPrefix(plain, "these ") && strings.HasSuffix(plain, "will be built:"),
		strings.HasPrefix(plain, "this derivation will be built:"):
		t.collecting = true
		return true
	case t.collecting && strings.HasPrefix(msg, "  /nix/store/") && strings.HasSuffix(plain, ".drv"):
		if !t.plannedSet[plain] {
			t.plannedSet[plain] = true
			t.planned = append(t.planned, plain)
			t.graphPending = true
		}
		return true
	}
	t.collecting = false
	return false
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

	switch ev.Action {
	case "start":
		switch ev.Type {
		case actBuilds:
			t.buildsActID = ev.ID
		case actCopyPaths:
			t.copyPathsActID = ev.ID
		case actBuild:
			name := extractDrvName(ev.Fields, ev.Text)
			t.acts[ev.ID] = &activity{kind: "build", name: name, drv: fieldString(ev.Fields, 0), host: fieldHost(ev.Fields, 1), started: t.now(), estimate: t.times.Estimate(name)}
			t.builtCnt++
			return t.update("building " + name)
		case actCopyPath:
			name := extractStoreLabel(ev.Fields, ev.Text)
			if name == "" {
				break
			}
			from, to := fieldString(ev.Fields, 1), fieldString(ev.Fields, 2)
			a := &activity{kind: "fetch", name: name, host: storeHost(from), started: t.now()}
			if isLocalStore(from) && !isLocalStore(to) {
				a.kind, a.host = "upload", storeHost(to)
			}
			t.acts[ev.ID] = a
			verb := "fetching "
			if a.kind == "upload" {
				verb = "uploading "
			}
			return t.update(verb + name)
		}

	case "stop":
		a, ok := t.acts[ev.ID]
		if !ok {
			break
		}
		delete(t.acts, ev.ID)
		if a.kind == "build" {
			// Nix reports failures after stop, so durations wait for CommitTimes.
			if t.stopped == nil {
				t.stopped = map[string]time.Duration{}
			}
			t.stopped[a.name] = t.now().Sub(a.started)
		} else {
			t.fetchesFinished++
		}
		t.pushFinished(protocol.ActiveBuild{
			Kind:      a.kind,
			Name:      a.name,
			Drv:       a.drv,
			Host:      a.host,
			Status:    "done",
			ElapsedMS: t.now().Sub(a.started).Milliseconds(),
			BytesDone: max(a.bytesDone, a.bytesExp),
		})
		return t.update("")

	case "result":
		switch ev.Type {
		case resSetPhase:
			if a, ok := t.acts[ev.ID]; ok {
				if phase := fieldString(ev.Fields, 0); phase != "" {
					a.phase = phase
					return t.update("building " + a.name + " (" + phase + ")")
				}
			}
		case resProgress:
			done, expected, running, failed := fieldInt(ev.Fields, 0), fieldInt(ev.Fields, 1), fieldInt(ev.Fields, 2), fieldInt(ev.Fields, 3)
			switch ev.ID {
			case t.buildsActID:
				t.buildDone, t.buildExpected, t.buildRunning, t.buildFailed = done, expected, running, failed
				return BuildProgress{Stats: t.Stats()}, true
			case t.copyPathsActID:
				t.fetchDone, t.fetchExpected = done, expected
				return BuildProgress{Stats: t.Stats()}, true
			}
			if a, ok := t.acts[ev.ID]; ok && a.kind != "build" {
				a.bytesDone, a.bytesExp = done, expected
				if t.now().Sub(t.lastEmit) >= progressThrottle {
					return t.update("")
				}
			}
		case resBuildLogLine, resPostBuildLogLine:
			if a, ok := t.acts[ev.ID]; ok {
				if line := strings.TrimRight(fieldString(ev.Fields, 0), " \t\r"); line != "" {
					return BuildProgress{Log: &protocol.BuildLog{Name: logName(a.name), Line: line}}, true
				}
			}
		}

	case "msg":
		if ev.Level <= 3 && t.collectPlanned(ev.Msg) {
			break
		}
		msg := strings.TrimSpace(ev.Msg)
		if msg == "" || ev.Level > 1 {
			break
		}
		if ev.Level == 0 {
			// Like nom, drop cascade noise; the root failure already explains it.
			if strings.Contains(msg, "dependencies of derivation") {
				break
			}
			if drv := failedDrv(msg); drv != "" {
				t.markFailed(drv)
				p, _ := t.update(msg)
				return p, true
			}
			return BuildProgress{Line: msg}, true
		}
		first, _, _ := strings.Cut(msg, "\n")
		if !isNoisyGitLine(first) {
			return BuildProgress{Line: first}, true
		}
	}
	return BuildProgress{}, false
}

func (t *LogTracker) pushFinished(f protocol.ActiveBuild) {
	t.finished = append(t.finished, f)
	// Failed entries are sticky; trim the oldest successful ones first.
	for len(t.finished) > recentFinished {
		idx := slices.IndexFunc(t.finished, func(b protocol.ActiveBuild) bool { return b.Status != "failed" })
		if idx < 0 {
			idx = 0
		}
		t.finished = slices.Delete(t.finished, idx, idx+1)
	}
}

// CommitTimes records the durations of builds that finished without failing.
func (t *LogTracker) CommitTimes() {
	for name, d := range t.stopped {
		t.times.Record(name, d)
	}
	clear(t.stopped)
}

func (t *LogTracker) markFailed(drv string) {
	name := shortDrvLabel(drv)
	delete(t.stopped, name)
	for id, a := range t.acts {
		if a.kind == "build" && (a.drv == drv || a.name == name) {
			delete(t.acts, id)
			t.pushFinished(protocol.ActiveBuild{Kind: "build", Name: name, Drv: a.drv, Host: a.host, Phase: a.phase, Status: "failed", ElapsedMS: t.now().Sub(a.started).Milliseconds()})
			return
		}
	}
	for i := range t.finished {
		if t.finished[i].Kind == "build" && (t.finished[i].Drv == drv || t.finished[i].Name == name) {
			t.finished[i].Status = "failed"
			return
		}
	}
	t.pushFinished(protocol.ActiveBuild{Kind: "build", Name: name, Drv: drv, Status: "failed"})
}

var (
	failedDrvRe = regexp.MustCompile(`(?:builder for|build of) '(/nix/store/[^']+\.drv)'[^\n]*failed|Cannot build '(/nix/store/[^']+\.drv)'`)
	ansiRe      = regexp.MustCompile(`\x1b\[[0-9;]*m`)
)

// failedDrv extracts the .drv path from a Nix build-failure message.
func failedDrv(msg string) string {
	m := failedDrvRe.FindStringSubmatch(ansiRe.ReplaceAllString(msg, ""))
	if m == nil {
		return ""
	}
	return cmp.Or(m[1], m[2])
}

func isNoisyGitLine(s string) bool {
	return strings.HasPrefix(s, "remote:") ||
		strings.HasPrefix(s, "From ") ||
		strings.HasPrefix(s, "* branch") ||
		strings.HasPrefix(s, "* [new") ||
		strings.HasPrefix(s, "warning: redirecting to ")
}

func fieldString(fields []json.RawMessage, i int) string {
	if i >= len(fields) {
		return ""
	}
	var s string
	_ = json.Unmarshal(fields[i], &s)
	return s
}

func fieldInt(fields []json.RawMessage, i int) int64 {
	if i >= len(fields) {
		return 0
	}
	var n int64
	_ = json.Unmarshal(fields[i], &n)
	return n
}

func fieldHost(fields []json.RawMessage, i int) string {
	return storeHost(fieldString(fields, i))
}

func isLocalStore(uri string) bool {
	switch {
	case uri == "", uri == "local", uri == "daemon", uri == "auto",
		strings.HasPrefix(uri, "local?"), strings.HasPrefix(uri, "daemon?"),
		strings.HasPrefix(uri, "unix://"), strings.HasPrefix(uri, "/"):
		return true
	}
	return false
}

// storeHost shortens a store/machine URI ("ssh-ng://root@beef", "https://cache.nixos.org") to a host label.
func storeHost(uri string) string {
	if isLocalStore(uri) {
		return ""
	}
	if u, err := url.Parse(uri); err == nil && u.Host != "" {
		return u.Hostname()
	}
	if _, rest, ok := strings.Cut(uri, "@"); ok {
		return rest
	}
	return uri
}

func extractDrvName(fields []json.RawMessage, fallback string) string {
	if p := fieldString(fields, 0); p != "" {
		return shortDrvLabel(p)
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
	if p := fieldString(fields, 0); strings.HasPrefix(p, "/nix/store/") {
		return shortDrvLabel(p)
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

// logName is the prefix nom puts on build output: the package name without its version.
func logName(name string) string {
	if pname, _ := splitNameVersion(name); pname != "" {
		return pname
	}
	return name
}
