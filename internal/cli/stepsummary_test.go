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
	t.Setenv("GITHUB_SERVER_URL", "https://github.com")
	t.Setenv("GITHUB_REPOSITORY", "me/dots")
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

func stokerBump() *protocol.ClosureDiff {
	return &protocol.ClosureDiff{
		Updated:   []protocol.PackageChange{{Name: "stoker", Versions: []protocol.VersionDiff{{Old: "34dcaa2", New: "2c70b0b", OldCount: 1, NewCount: 1}}}},
		FromPaths: 10, ToPaths: 11, AddedPaths: 2, RemovedPaths: 1,
	}
}

func TestStepSummary(t *testing.T) {
	many := &protocol.ClosureDiff{
		Updated: []protocol.PackageChange{
			{Name: "ada", Status: "upgraded", SizeDelta: 207053, Versions: []protocol.VersionDiff{{Old: "4.0.0", New: "4.1.1", OldCount: 1, NewCount: 1}}},
			{Name: "bash", Status: "changed", SizeDelta: 100},
			{Name: "openssl", Status: "upgraded", Versions: []protocol.VersionDiff{{New: "3.5.10", NewCount: 1}}},
		},
		Removed: []protocol.PackageChange{{Name: "halloy", Status: "removed", SizeDelta: -2 << 20, Versions: []protocol.VersionDiff{{Old: "1.0", OldCount: 1}}}},
	}
	route := func(node, prev string) protocol.Event {
		return protocol.Event{Node: node, Phase: protocol.PhaseRoute, Msg: "building on " + node + " (builder role)", PrevRev: prev}
	}
	ok := func(node string, ms int64, diff *protocol.ClosureDiff) protocol.Event {
		return protocol.Event{Node: node, Phase: protocol.PhaseConfirm, Status: "ok", DurationMS: ms, Diff: diff}
	}
	md := stepSummary(t, nil,
		protocol.Event{Phase: protocol.PhaseFetch, Status: "ok", Msg: "resolved commit 43a1c25b8779"},
		route("prattle", "5650f7df14aa"), ok("prattle", 87000, stokerBump()),
		route("terebithia", "43a1c25b8779"), ok("terebithia", 111000, &protocol.ClosureDiff{FromPaths: 8, ToPaths: 8}),
		route("beef", ""), ok("beef", 83000, many),
		protocol.Event{Node: "idle", Phase: protocol.PhaseEval, Status: "skipped", DurationMS: 9000},
		protocol.Event{Node: "bad", Phase: protocol.PhaseBuild, Status: "failed", Error: "builder failed:\n```\nboom\n```"},
	)
	want := "| status | host | commits | changes |\n|---|---|---|---|\n" +
		"| `Deployed`&nbsp;in&nbsp;`1m27s` | `prattle` | [`5650f7d`](https://github.com/me/dots/commit/5650f7df14aa)&nbsp;→&nbsp;[`43a1c25`](https://github.com/me/dots/commit/43a1c25b8779)&nbsp;([diff](https://github.com/me/dots/compare/5650f7df14aa...43a1c25b8779)) | `stoker` `34dcaa2` → `2c70b0b` |\n" +
		"| `Deployed`&nbsp;in&nbsp;`1m51s` | `terebithia` | [`43a1c25`](https://github.com/me/dots/commit/43a1c25b8779) | config only |\n" +
		"| `Deployed`&nbsp;in&nbsp;`1m23s` | `beef` | [`43a1c25`](https://github.com/me/dots/commit/43a1c25b8779) | 4 packages |\n" +
		"| `Unchanged`&nbsp;in&nbsp;`9s` | `idle` |  |  |\n" +
		"| `Failed` | `bad` |  |  |\n"
	if !strings.HasPrefix(md, want) {
		t.Errorf("got:\n%s\nwant prefix:\n%s", md, want)
	}
	for _, w := range []string{"<details><summary>beef packages</summary>\n\n| package | change | size |\n|---|---|---|\n" +
		"| `ada` | `4.0.0` → `4.1.1` | +202.2&nbsp;KiB |\n| `bash` | rebuilt |  |\n| `openssl` | added `3.5.10` |  |\n| `halloy` | removed `1.0` | -2.00&nbsp;MiB |\n\n</details>", "````\nbuilder failed:\n```\nboom\n```\n````"} {
		if !strings.Contains(md, w) {
			t.Errorf("missing %q", w)
		}
	}
	if strings.Count(md, "<details>") != 1 {
		t.Error("only a long package list needs a fold")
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
	for _, want := range []string{"deploy stream ended without completion event", "| `Canceled` | `prattle` |"} {
		if !strings.Contains(md, want) {
			t.Errorf("missing %q", want)
		}
	}
}
