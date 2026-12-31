package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

func stepSummary(t *testing.T, deployErr error, events ...protocol.Event) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "summary.md")
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("GITHUB_STEP_SUMMARY", path)
	ui := newDeployUI(&bytes.Buffer{})
	for _, ev := range events {
		ui.HandleEvent(ev)
	}
	ui.Close(deployErr)
	md, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + string(md))
	return string(md)
}

func TestStepSummaryConfigOnlyAndFailure(t *testing.T) {
	active := []protocol.ActiveBuild{
		{Kind: "build", Name: "etc", Drv: "etc.drv", Status: "done", ElapsedMS: 100},
		{Kind: "build", Name: "system-units", Drv: "units.drv", Status: "done", ElapsedMS: 2000},
		{Kind: "build", Name: "pear-0.1.0", Drv: "pear.drv", Status: "done", ElapsedMS: 184000},
	}
	md := stepSummary(t, nil,
		protocol.Event{Phase: protocol.PhaseFetch, Status: "offline", Msg: "coordinator is offline"},
		protocol.Event{Node: "terebithia", Phase: protocol.PhaseBuild, Active: &active},
		protocol.Event{Node: "terebithia", Phase: protocol.PhaseConfirm, Status: "ok", DurationMS: 317000, Diff: &protocol.ClosureDiff{
			FromPaths: 1884, ToPaths: 1884, AddedPaths: 8, RemovedPaths: 8, FromBytes: 1 << 30, ToBytes: 1<<30 + 166<<10,
		}},
		protocol.Event{Node: "prattle", Phase: protocol.PhaseBuild, Status: "failed", Error: "builder failed:\n```\nboom\n```"},
		protocol.Event{Phase: protocol.PhaseDone, Status: "failed", Msg: "one or more nodes failed"},
	)
	for _, want := range []string{
		"1 deployed, 1 failed in",
		"> coordinator is offline;",
		"| terebithia | ✔ deployed | 5m17s | config only | 1884 (+8, -8) | 1.00 GiB (+166.0 KiB) |",
		"builds (3)",
		"✔ pear-0.1.0 ⏱ 3m04s\n✔ system-units ⏱ 2s\n… and 1 more",
		"| prattle | ⚠ failed |",
		"````\nbuilder failed:\n```\nboom\n```\n````",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(md, "package changes") {
		t.Error("a config-only deploy has no package changes to list")
	}
}

func TestStepSummaryDeployError(t *testing.T) {
	md := stepSummary(t, nil, protocol.Event{Phase: protocol.PhaseDone, Status: "failed", Error: "fetch failed: no such rev"})
	if !strings.Contains(md, "fetch failed: no such rev") || strings.Contains(md, "| host |") {
		t.Errorf("a deploy that never reached a node should report just its error:\n%s", md)
	}
}

func TestStepSummaryDroppedStream(t *testing.T) {
	md := stepSummary(t, errors.New("deploy stream ended without completion event"),
		protocol.Event{Node: "prattle", Phase: protocol.PhaseBuild, Msg: "building etc"})
	for _, want := range []string{"deploy stream ended without completion event", "| prattle | canceled |"} {
		if !strings.Contains(md, want) {
			t.Errorf("missing %q", want)
		}
	}
}
