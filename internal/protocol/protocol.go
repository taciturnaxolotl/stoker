package protocol

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Duration wraps time.Duration with human-readable TOML/JSON text marshaling.
type Duration struct {
	time.Duration
}

func (d *Duration) UnmarshalText(text []byte) error {
	s := strings.TrimSpace(string(text))
	if s == "" {
		d.Duration = 0
		return nil
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	d.Duration = parsed
	return nil
}

func (d Duration) MarshalText() ([]byte, error) {
	return []byte(d.String()), nil
}

// ActivationStatus represents the lifecycle of an activation on an agent.
type ActivationStatus string

const (
	ActivationActivating      ActivationStatus = "activating"
	ActivationAwaitingConfirm ActivationStatus = "awaiting_confirm"
	ActivationConfirming      ActivationStatus = "confirming"
	ActivationConfirmed       ActivationStatus = "confirmed"
	ActivationRollingBack     ActivationStatus = "rolling_back"
	ActivationRolledBack      ActivationStatus = "rolled_back"
	ActivationFailed          ActivationStatus = "failed"
)

// IsActive reports whether an activation holds the host deploy lock.
func (s ActivationStatus) IsActive() bool {
	return s == ActivationActivating ||
		s == ActivationAwaitingConfirm ||
		s == ActivationConfirming ||
		s == ActivationRollingBack
}

// EventPhase identifies the stage of a streamed deploy event.
type EventPhase string

const (
	PhaseFetch    EventPhase = "fetch"
	PhaseEval     EventPhase = "eval"
	PhaseRoute    EventPhase = "route"
	PhaseBuild    EventPhase = "build"
	PhaseDiff     EventPhase = "diff"
	PhaseActivate EventPhase = "activate"
	PhaseConfirm  EventPhase = "confirm"
	PhaseRollback EventPhase = "rollback"
	PhaseDone     EventPhase = "done"
)

// StatusChanged marks the eval event of a host that is about to be deployed.
const StatusChanged = "changed"

// BuildEventType identifies the kind of line streamed from POST /build.
type BuildEventType string

const (
	BuildEventLog    BuildEventType = "log"
	BuildEventResult BuildEventType = "result"
	BuildEventError  BuildEventType = "error"
)

// PendingState is persisted atomically on the agent so both the agent
// (across self-upgrades) and the independent watchdog share the same truth.
type PendingState struct {
	DeployID        string           `json:"deploy_id"`
	PreviousPath    string           `json:"previous_path"`
	TargetPath      string           `json:"target_path"`
	DrvPath         string           `json:"drv_path,omitempty"`
	Rev             string           `json:"rev,omitempty"`
	Platform        string           `json:"platform"`
	TwoStage        bool             `json:"two_stage,omitempty"`
	ConfirmTimeout  Duration         `json:"confirm_timeout,omitzero"`
	StartedAt       time.Time        `json:"started_at"`
	ConfirmDeadline time.Time        `json:"confirm_deadline"`
	Status          ActivationStatus `json:"status"`
	Error           string           `json:"error,omitempty"`
	ActivatorUnit   string           `json:"activator_unit,omitempty"`
	ActivatorPID    int              `json:"activator_pid,omitempty"`
	WatchdogUnit    string           `json:"watchdog_unit,omitempty"`
	WatchdogPID     int              `json:"watchdog_pid,omitempty"`
	LogFile         string           `json:"log_file,omitempty"`
	Diff            *ClosureDiff     `json:"diff,omitempty"`
}

// --- Coordinator API ---

type DeployRequest struct {
	Rev              string   `json:"rev,omitempty"`
	Nodes            []string `json:"nodes,omitempty"`
	DryRun           bool     `json:"dry_run,omitempty"`
	Force            bool     `json:"force,omitempty"`
	CancelInProgress bool     `json:"cancel_in_progress,omitempty"`
}

// ActiveDeploy describes an in-progress deploy or rollback tracked by the coordinator.
type ActiveDeploy struct {
	DeployID    string     `json:"deploy_id"`
	Phase       EventPhase `json:"phase"`
	Rev         string     `json:"rev,omitempty"`
	TriggeredBy string     `json:"triggered_by,omitempty"`
	StartedAt   time.Time  `json:"started_at"`
}

type DiffRequest struct {
	Rev   string   `json:"rev,omitempty"`
	Nodes []string `json:"nodes,omitempty"`
}

// WorktreeBasisResponse lists commits the coordinator already holds, which a
// client leaves out of an uploaded working tree.
type WorktreeBasisResponse struct {
	Commits []string `json:"commits"`
}

type DiffNodeResult struct {
	Node          string       `json:"node"`
	System        string       `json:"system"`
	Platform      string       `json:"platform"`
	Changed       bool         `json:"changed"`
	New           bool         `json:"new,omitempty"` // not in the trusted fleet, so nothing was compared
	CurrentSystem string       `json:"current_system,omitempty"`
	TargetPath    string       `json:"target_path,omitempty"`
	DrvPath       string       `json:"drv_path,omitempty"`
	Diff          *ClosureDiff `json:"diff,omitempty"`
	Error         string       `json:"error,omitempty"`
}

type DiffResponse struct {
	Rev   string           `json:"rev"`
	Nodes []DiffNodeResult `json:"nodes"`
}

type RollbackRequest struct {
	Nodes []string `json:"nodes"`
}

type RollbackNodeResult struct {
	Node         string `json:"node"`
	Status       string `json:"status"`
	PreviousPath string `json:"previous_path,omitempty"`
	Error        string `json:"error,omitempty"`
}

type RollbackResponse struct {
	Results []RollbackNodeResult `json:"results"`
}

type NodeStatusSummary struct {
	Node          string        `json:"node"`
	Address       string        `json:"address"`
	System        string        `json:"system"`
	Platform      string        `json:"platform"`
	Role          string        `json:"role"`
	Reachable     bool          `json:"reachable"`
	CurrentSystem string        `json:"current_system,omitempty"`
	LastDrv       string        `json:"last_drv,omitempty"`
	LastRev       string        `json:"last_rev,omitempty"`
	LastDeployAt  *time.Time    `json:"last_deploy_at,omitempty"`
	LastStatus    string        `json:"last_status,omitempty"`
	Active        *ActiveDeploy `json:"active,omitempty"`
	Pending       *PendingState `json:"pending,omitempty"`
	UptimeSeconds int64         `json:"uptime_seconds,omitempty"`
	Error         string        `json:"error,omitempty"`
}

type FleetStatusResponse struct {
	CoordinatorTime time.Time           `json:"coordinator_time"`
	RepoURL         string              `json:"repo_url,omitempty"`
	DefaultBranch   string              `json:"default_branch,omitempty"`
	Nodes           []NodeStatusSummary `json:"nodes"`
}

// ActiveBuild represents a single Nix build or transfer activity, nom-style.
type ActiveBuild struct {
	Kind   string `json:"kind"` // "build", "fetch" (download), or "upload"
	Name   string `json:"name"`
	Drv    string `json:"drv,omitempty"` // .drv path for builds; keys into BuildGraph
	Phase  string `json:"phase,omitempty"`
	Host   string `json:"host,omitempty"`   // remote builder or substituter, empty for local
	Status string `json:"status,omitempty"` // "" running, "done", or "failed"
	// ElapsedMS is the running time at snapshot, or the total duration once finished.
	ElapsedMS int64 `json:"elapsed_ms,omitempty"`
	// EstimateMS is the median of past builds of this derivation, if known.
	EstimateMS int64 `json:"estimate_ms,omitempty"`
	BytesDone  int64 `json:"bytes_done,omitempty"`
	BytesExp   int64 `json:"bytes_expected,omitempty"`
}

// BuildLog is one line of a derivation's build output.
type BuildLog struct {
	Name string `json:"name"`
	Line string `json:"line"`
}

// BuildGraph is the set of derivations a build will realise and how they
// depend on each other, read from the .drv files on the building host.
type BuildGraph struct {
	Nodes []GraphNode `json:"nodes"`
}

// GraphNode is one planned derivation; Deps index into BuildGraph.Nodes.
type GraphNode struct {
	Drv  string `json:"drv"`
	Name string `json:"name"`
	Deps []int  `json:"deps,omitempty"`
}

// BuildStats holds structured nom-style build and fetch progress counters.
type BuildStats struct {
	Running       int64 `json:"running,omitempty"`
	Done          int64 `json:"done,omitempty"`
	Expected      int64 `json:"expected,omitempty"`
	Failed        int64 `json:"failed,omitempty"`
	FetchRunning  int64 `json:"fetch_running,omitempty"`
	FetchDone     int64 `json:"fetch_done,omitempty"`
	FetchExpected int64 `json:"fetch_expected,omitempty"`
}

// Event is a single NDJSON line streamed from coordinator to CLI / CI.
type Event struct {
	Timestamp  time.Time      `json:"ts"`
	Node       string         `json:"node,omitempty"`
	Phase      EventPhase     `json:"phase"`
	Status     string         `json:"status,omitempty"`
	Msg        string         `json:"msg,omitempty"`
	DurationMS int64          `json:"duration_ms,omitempty"`
	Diff       *ClosureDiff   `json:"diff,omitempty"`
	Active     *[]ActiveBuild `json:"active,omitempty"`
	BuildStats *BuildStats    `json:"build_stats,omitempty"`
	Graph      *BuildGraph    `json:"graph,omitempty"`
	Log        *BuildLog      `json:"log,omitempty"`
	Error      string         `json:"error,omitempty"`
	PrevRev    string         `json:"prev_rev,omitempty"` // on the route event: what the node ran before
}

// HistoryEntry is persisted in coordinator's history.jsonl ring buffer.
type HistoryEntry struct {
	DeployID    string       `json:"deploy_id"`
	Timestamp   time.Time    `json:"ts"`
	Node        string       `json:"node"`
	Rev         string       `json:"rev"`
	TargetPath  string       `json:"target_path,omitempty"`
	DrvPath     string       `json:"drv_path,omitempty"`
	Status      string       `json:"status"`
	DurationMS  int64        `json:"duration_ms"`
	Diff        *ClosureDiff `json:"diff,omitempty"`
	Error       string       `json:"error,omitempty"`
	TriggeredBy string       `json:"triggered_by,omitempty"`
}

// --- Agent API ---

type AgentStatusResponse struct {
	Hostname      string        `json:"hostname"`
	System        string        `json:"system"`
	Platform      string        `json:"platform"`
	CurrentSystem string        `json:"current_system"`
	LastDrv       string        `json:"last_drv,omitempty"`
	LastRev       string        `json:"last_rev,omitempty"`
	Pending       *PendingState `json:"pending,omitempty"`
	Locked        bool          `json:"locked"`
	ActiveDeploy  string        `json:"active_deploy,omitempty"`
	UptimeSeconds int64         `json:"uptime_seconds"`
}

type BuildRequest struct {
	RepoURL          string `json:"repo_url,omitempty"`
	Rev              string `json:"rev,omitempty"`
	FlakeAttr        string `json:"flake_attr,omitempty"`
	DrvPath          string `json:"drv_path,omitempty"`
	System           string `json:"system,omitempty"`
	PushCache        bool   `json:"push_cache,omitempty"`
	RequireCachePush bool   `json:"require_cache_push,omitempty"`
}

type BuildEvent struct {
	Timestamp  time.Time      `json:"ts"`
	Type       BuildEventType `json:"type"`
	Line       string         `json:"line,omitempty"`
	Active     *[]ActiveBuild `json:"active,omitempty"`
	BuildStats *BuildStats    `json:"build_stats,omitempty"`
	Graph      *BuildGraph    `json:"graph,omitempty"`
	Log        *BuildLog      `json:"log,omitempty"`
	OutPath    string         `json:"out_path,omitempty"`
	DrvPath    string         `json:"drv_path,omitempty"`
	BuiltDrvs  int            `json:"built_drvs,omitempty"`
	Error      string         `json:"error,omitempty"`
}

type ActivateRequest struct {
	DeployID       string   `json:"deploy_id"`
	TargetPath     string   `json:"target_path"`
	DrvPath        string   `json:"drv_path,omitempty"`
	Rev            string   `json:"rev,omitempty"`
	ConfirmTimeout Duration `json:"confirm_timeout,omitzero"`
	TwoStage       *bool    `json:"two_stage,omitempty"`
}

type ActivateResponse struct {
	DeployID     string           `json:"deploy_id"`
	Status       ActivationStatus `json:"status"`
	PreviousPath string           `json:"previous_path"`
	TargetPath   string           `json:"target_path"`
}

type ActivationStateResponse struct {
	DeployID        string           `json:"deploy_id"`
	Status          ActivationStatus `json:"status"`
	PreviousPath    string           `json:"previous_path,omitempty"`
	TargetPath      string           `json:"target_path,omitempty"`
	ConfirmDeadline *time.Time       `json:"confirm_deadline,omitempty"`
	Error           string           `json:"error,omitempty"`
	LogTail         string           `json:"log_tail,omitempty"`
	Diff            *ClosureDiff     `json:"diff,omitempty"`
}

type ConfirmResponse struct {
	DeployID string           `json:"deploy_id"`
	Status   ActivationStatus `json:"status"`
}

type AgentRollbackResponse struct {
	Status       string `json:"status"`
	PreviousPath string `json:"previous_path,omitempty"`
	Error        string `json:"error,omitempty"`
}

type DiffPathsRequest struct {
	FromPath string `json:"from_path"`
	ToPath   string `json:"to_path"`
}

// --- Closure Diff ---

type PackageChange struct {
	Name       string `json:"name"`
	OldVersion string `json:"old_version,omitempty"`
	NewVersion string `json:"new_version,omitempty"`
	// dix-style detail. Status is upgraded|downgraded|changed|mixed|added|removed;
	// Selection is selected|newly_selected|unselected|newly_unselected.
	Status    string        `json:"status,omitempty"`
	Selection string        `json:"selection,omitempty"`
	Versions  []VersionDiff `json:"versions,omitempty"`
	Omitted   bool          `json:"omitted,omitempty"` // some versions are identical on both sides
	SizeDelta int64         `json:"size_delta,omitempty"`
}

// VersionDiff pairs one old version with one new version. A zero count means
// that side is absent (a version was added or removed); equal versions with
// different counts mean only the number of store paths changed.
type VersionDiff struct {
	Old      string `json:"old,omitempty"`
	New      string `json:"new,omitempty"`
	OldCount int    `json:"old_count,omitempty"`
	NewCount int    `json:"new_count,omitempty"`
}

type ClosureDiff struct {
	Added        []PackageChange `json:"added,omitempty"`
	Removed      []PackageChange `json:"removed,omitempty"`
	Updated      []PackageChange `json:"updated,omitempty"`
	FromPaths    int             `json:"from_paths,omitempty"`
	ToPaths      int             `json:"to_paths,omitempty"`
	AddedPaths   int             `json:"added_paths,omitempty"`
	RemovedPaths int             `json:"removed_paths,omitempty"`
	FromBytes    int64           `json:"from_bytes,omitempty"`
	ToBytes      int64           `json:"to_bytes,omitempty"`
	Hidden       int             `json:"hidden,omitempty"`
	Summary      string          `json:"summary,omitempty"`
}

// --- NDJSON Helpers ---

// NDJSONWriter streams newline-delimited JSON objects safely across goroutines.
type NDJSONWriter struct {
	mu      sync.Mutex
	flusher http.Flusher
	enc     *json.Encoder
}

func NewNDJSONWriter(w io.Writer) *NDJSONWriter {
	f, _ := w.(http.Flusher)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return &NDJSONWriter{flusher: f, enc: enc}
}

func (nw *NDJSONWriter) Write(v any) error {
	nw.mu.Lock()
	defer nw.mu.Unlock()
	if err := nw.enc.Encode(v); err != nil {
		return err
	}
	if nw.flusher != nil {
		nw.flusher.Flush()
	}
	return nil
}

// ReadNDJSON reads newline-delimited JSON objects from r until EOF.
func ReadNDJSON[T any](r io.Reader, fn func(T) error) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var item T
		if err := json.Unmarshal(line, &item); err != nil {
			return fmt.Errorf("decode ndjson: %w", err)
		}
		if err := fn(item); err != nil {
			return err
		}
	}
	return scanner.Err()
}
