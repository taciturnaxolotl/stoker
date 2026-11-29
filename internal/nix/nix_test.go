package nix

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

func TestValidateStorePath(t *testing.T) {
	valid := []string{
		"/nix/store/0123456789abcdfghijklmnpqrsvwxyz-nixos-system-host-24.11",
		"/nix/store/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-foo.drv",
	}
	for _, p := range valid {
		if err := ValidateStorePath(p); err != nil {
			t.Errorf("ValidateStorePath(%q) unexpected error: %v", p, err)
		}
	}

	invalid := []string{
		"",
		"/etc/passwd",
		"/nix/store/../etc/passwd",
		"/nix/store/short-foo",
		"/nix/store/0123456789abcdfghijklmnpqrsvwxyz-foo/bar",
		"/nix/store/eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee-has-invalid-e",
	}
	for _, p := range invalid {
		if err := ValidateStorePath(p); err == nil {
			t.Errorf("ValidateStorePath(%q) expected error, got nil", p)
		}
	}
}

func TestToplevelTarget(t *testing.T) {
	if got := ToplevelTarget("git+file:///repo?rev=abc", "nixosConfigurations.web"); got != "git+file:///repo?rev=abc#nixosConfigurations.web.config.system.build.toplevel" {
		t.Fatalf("got %q", got)
	}
	if got := ToplevelTarget("git+file:///repo?rev=abc", "nixosConfigurations.web.config.system.build.toplevel"); got != "git+file:///repo?rev=abc#nixosConfigurations.web.config.system.build.toplevel" {
		t.Fatalf("got %q", got)
	}
}

func TestParseDryRunAndLightBuild(t *testing.T) {
	sample := `
these 3 derivations will be built:
  /nix/store/0123456789abcdfghijklmnpqrsvwxyz-etc.drv
  /nix/store/0123456789abcdfghijklmnpqrsvwxyz-unit-stoker-agent.service.drv
  /nix/store/0123456789abcdfghijklmnpqrsvwxyz-nixos-system-vps-25.05.drv
these 2 paths will be fetched (12.00 MiB download):
  /nix/store/0123456789abcdfghijklmnpqrsvwxyz-ripgrep-14.1.0
`
	drvs := ParseDryRunDrvs(sample)
	if len(drvs) != 3 {
		t.Fatalf("got %d drvs, want 3: %v", len(drvs), drvs)
	}

	if ok, reason := IsLightBuild(drvs, 25); !ok {
		t.Fatalf("expected light build, got false (%s)", reason)
	}
	if ok, _ := IsLightBuild(drvs, 0); ok {
		t.Fatalf("budget=0 must force offload when derivations need building")
	}

	heavy := slices.Concat(drvs, []string{"/nix/store/0123456789abcdfghijklmnpqrsvwxyz-rustc-1.85.0.drv"})
	if ok, _ := IsLightBuild(heavy, 25); ok {
		t.Fatalf("expected heavy derivation to trigger offload")
	}
}

func TestComputeClosureDiff(t *testing.T) {
	from := []string{
		"/nix/store/0123456789abcdfghijklmnpqrsvwxyz-curl-8.9.0",
		"/nix/store/0123456789abcdfghijklmnpqrsvwxyz-openssl-3.0.14",
		"/nix/store/0123456789abcdfghijklmnpqrsvwxyz-oldpkg-1.0.0",
	}
	to := []string{
		"/nix/store/0123456789abcdfghijklmnpqrsvwxyz-curl-8.10.1",
		"/nix/store/0123456789abcdfghijklmnpqrsvwxyz-openssl-3.0.14",
		"/nix/store/0123456789abcdfghijklmnpqrsvwxyz-newpkg-2.3.4",
	}
	diff := ComputeClosureDiff(from, to)
	if len(diff.Added) != 1 || diff.Added[0].Name != "newpkg" {
		t.Fatalf("unexpected added: %+v", diff.Added)
	}
	if len(diff.Removed) != 1 || diff.Removed[0].Name != "oldpkg" {
		t.Fatalf("unexpected removed: %+v", diff.Removed)
	}
	if len(diff.Updated) != 1 || diff.Updated[0].Name != "curl" || diff.Updated[0].OldVersion != "8.9.0" || diff.Updated[0].NewVersion != "8.10.1" {
		t.Fatalf("unexpected updated: %+v", diff.Updated)
	}

	// Git short-rev versions starting with a-f should still pair with 0-9 revs as updates.
	revDiff := ComputeClosureDiff(
		[]string{"/nix/store/0123456789abcdfghijklmnpqrsvwxyz-stoker-cb6d61e"},
		[]string{"/nix/store/1123456789abcdfghijklmnpqrsvwxyz-stoker-4f212c2"},
	)
	if len(revDiff.Updated) != 1 || revDiff.Updated[0].Name != "stoker" || revDiff.Updated[0].OldVersion != "cb6d61e" || revDiff.Updated[0].NewVersion != "4f212c2" {
		t.Fatalf("unexpected git-rev diff: %+v", revDiff)
	}
}

func TestLogTrackerInternalJSON(t *testing.T) {
	now := time.Unix(1000, 0)
	tr := NewLogTracker()
	tr.now = func() time.Time { return now }

	tr.ParseEvent(`@nix {"action":"start","id":1,"type":104,"text":""}`)
	ev, ok := tr.ParseEvent(`@nix {"action":"result","id":1,"type":105,"fields":[1,4,1,0]}`)
	if !ok || ev.Stats == nil || ev.Stats.Done != 1 || ev.Stats.Expected != 4 || ev.Stats.Running != 1 {
		t.Fatalf("resProgress: ok=%v stats=%+v", ok, ev.Stats)
	}

	ev, ok = tr.ParseEvent(`@nix {"action":"start","id":10,"type":105,"fields":["/nix/store/0123456789abcdfghijklmnpqrsvwxyz-stoker-0.1.drv","ssh-ng://root@beef",1,1],"text":"building"}`)
	if !ok || ev.Line != "building stoker-0.1" || ev.Active == nil || len(*ev.Active) != 1 {
		t.Fatalf("start build: ok=%v line=%q active=%+v", ok, ev.Line, ev.Active)
	}
	if a := (*ev.Active)[0]; a.Name != "stoker-0.1" || a.Host != "beef" || a.Kind != "build" {
		t.Fatalf("unexpected build activity: %+v", a)
	}

	now = now.Add(3 * time.Second)
	ev, _ = tr.ParseEvent(`@nix {"action":"result","id":10,"type":104,"fields":["buildPhase"]}`)
	if a := (*ev.Active)[0]; a.Phase != "buildPhase" || a.ElapsedMS != 3000 {
		t.Fatalf("setPhase: %+v", a)
	}

	ev, ok = tr.ParseEvent(`@nix {"action":"result","id":10,"type":101,"fields":["compiling main.go"]}`)
	if !ok || ev.Log == nil || ev.Log.Name != "stoker" || ev.Log.Line != "compiling main.go" {
		t.Fatalf("build output should be forwarded with its package name: ok=%v log=%+v", ok, ev.Log)
	}

	// Substitution: CopyPath (100) from a cache into the local store, with byte progress.
	tr.ParseEvent(`@nix {"action":"start","id":20,"type":100,"fields":["/nix/store/1123456789abcdfghijklmnpqrsvwxyz-curl-8.10.1","https://cache.nixos.org","local"]}`)
	now = now.Add(time.Second)
	ev, ok = tr.ParseEvent(`@nix {"action":"result","id":20,"type":105,"fields":[512,2048,0,0]}`)
	if !ok {
		t.Fatalf("expected byte progress update")
	}
	var fetch protocol.ActiveBuild
	for _, a := range *ev.Active {
		if a.Kind == "fetch" {
			fetch = a
		}
	}
	if fetch.Name != "curl-8.10.1" || fetch.Host != "cache.nixos.org" || fetch.BytesDone != 512 || fetch.BytesExp != 2048 {
		t.Fatalf("unexpected fetch: %+v", fetch)
	}
	// QueryPathInfo (109) must not be mistaken for a download.
	if _, ok := tr.ParseEvent(`@nix {"action":"start","id":21,"type":109,"fields":["/nix/store/2123456789abcdfghijklmnpqrsvwxyz-x-1","https://cache.nixos.org"]}`); ok {
		t.Fatalf("query path info should not produce an update")
	}

	ev, _ = tr.ParseEvent(`@nix {"action":"stop","id":20}`)
	if s := ev.Stats; s == nil || s.FetchDone != 1 || s.FetchRunning != 0 {
		t.Fatalf("fetch stop stats: %+v", ev.Stats)
	}

	ev, ok = tr.ParseEvent(`@nix {"action":"msg","level":0,"msg":"\u001b[31;1merror:\u001b[0m builder for '/nix/store/0123456789abcdfghijklmnpqrsvwxyz-stoker-0.1.drv' failed with exit code 1;\n       last 10 log lines:\n       > boom"}`)
	if !ok || !strings.Contains(ev.Line, "last 10 log lines") {
		t.Fatalf("expected full multi-line error, got %q", ev.Line)
	}
	var failed bool
	for _, a := range *ev.Active {
		if a.Name == "stoker-0.1" && a.Status == "failed" && a.Phase == "buildPhase" {
			failed = true
		}
	}
	if !failed {
		t.Fatalf("expected stoker-0.1 marked failed: %+v", *ev.Active)
	}
	if _, ok := tr.ParseEvent(`@nix {"action":"msg","level":0,"msg":"error: 1 dependencies of derivation '/nix/store/x-system.drv' failed to build"}`); ok {
		t.Fatalf("dependency cascade errors should be dropped")
	}
	if tr.BuiltCount() != 1 {
		t.Fatalf("BuiltCount = %d, want 1", tr.BuiltCount())
	}
}

func TestVersionOrdering(t *testing.T) {
	cases := []struct {
		a, b string
		ord  int
		ok   bool
	}{
		{"8.9.0", "8.10.1", -1, true},
		{"1.0", "1.0-rc1", 1, true},
		{"1.0", "1.0-unstable-2026-01-25", -1, true},
		{"cb6d61e", "4f212c2", 0, false},
		{"6.12.1", "6.12.1", 0, true},
	}
	for _, c := range cases {
		ord, ok := versionOrdering(c.a, c.b)
		if ord != c.ord || ok != c.ok {
			t.Errorf("versionOrdering(%q, %q) = (%d, %v), want (%d, %v)", c.a, c.b, ord, ok, c.ord, c.ok)
		}
	}
}

func TestClosureDiffDixDetail(t *testing.T) {
	h := func(i int, name string) string { return fmt.Sprintf("/nix/store/%032d-%s", i, name) }
	from := []PathInfo{
		{Path: h(1, "system-path"), References: []string{h(2, "curl-8.9.0")}},
		{Path: h(2, "curl-8.9.0"), NarSize: 1000},
		{Path: h(3, "openssl-3.0.14"), NarSize: 5 << 20},
		{Path: h(4, "glibc-2.40"), NarSize: 100},
	}
	to := []PathInfo{
		{Path: h(11, "system-path"), References: []string{h(12, "curl-8.10.1"), h(14, "glibc-2.40")}},
		{Path: h(12, "curl-8.10.1"), NarSize: 50000},
		{Path: h(13, "openssl-3.0.14"), NarSize: 7 << 20},
		{Path: h(14, "glibc-2.40"), NarSize: 100},
		{Path: h(15, "glibc-2.40"), NarSize: 100},
	}
	d := ComputeClosureDiffWithSizes(from, to)
	byName := map[string]protocol.PackageChange{}
	for _, pc := range d.Updated {
		byName[pc.Name] = pc
	}
	if c := byName["curl"]; c.Status != "upgraded" || c.Selection != "selected" || c.SizeDelta != 49000 {
		t.Fatalf("curl: %+v", c)
	}
	if o := byName["openssl"]; o.Status != "changed" || len(o.Versions) != 0 || o.SizeDelta != 2<<20 {
		t.Fatalf("openssl size-only change: %+v", o)
	}
	// A second copy of the same version is a count change, not a package change.
	if g, ok := byName["glibc"]; ok {
		t.Fatalf("glibc count-only change should be hidden: %+v", g)
	}
}

func TestParsePathInfoJSONAndSizes(t *testing.T) {
	arrJSON := `[{"path":"/nix/store/0123456789abcdfghijklmnpqrsvwxyz-foo-1.0","narSize":1024},{"path":"/nix/store/1123456789abcdfghijklmnpqrsvwxyz-bar-1.0","narSize":2048}]`
	mapJSON := `{"/nix/store/0123456789abcdfghijklmnpqrsvwxyz-foo-1.0":{"narSize":1024},"/nix/store/2123456789abcdfghijklmnpqrsvwxyz-bar-2.0":{"narSize":4096}}`

	fromInfo, err := ParsePathInfoJSON([]byte(arrJSON))
	if err != nil {
		t.Fatalf("ParsePathInfoJSON array: %v", err)
	}
	toInfo, err := ParsePathInfoJSON([]byte(mapJSON))
	if err != nil {
		t.Fatalf("ParsePathInfoJSON map: %v", err)
	}
	diff := ComputeClosureDiffWithSizes(fromInfo, toInfo)
	if diff.FromPaths != 2 || diff.ToPaths != 2 || diff.AddedPaths != 1 || diff.RemovedPaths != 1 {
		t.Fatalf("unexpected path counts: %+v", diff)
	}
	if diff.FromBytes != 3072 || diff.ToBytes != 5120 {
		t.Fatalf("unexpected byte sizes: from=%d to=%d", diff.FromBytes, diff.ToBytes)
	}
}

func TestParseInputDrvs(t *testing.T) {
	aterm := `Derive([("out","/nix/store/aaaa-root","","")],[("/nix/store/bbbb-mid-2.0.drv",["out"]),("/nix/store/cccc-other-3.0.drv",["dev","out"])],["/nix/store/dddd-src"],"x86_64-linux","/bin/sh",["-c","echo \"(x)\""],[("name","root")])`
	got, err := parseInputDrvs(aterm)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "/nix/store/bbbb-mid-2.0.drv" || got[1] != "/nix/store/cccc-other-3.0.drv" {
		t.Fatalf("parseInputDrvs = %v", got)
	}
}

func TestLogTrackerBuildsGraphFromPlan(t *testing.T) {
	p := func(n string) string { return "/nix/store/" + strings.Repeat("0", 32) + "-" + n + ".drv" }
	drvs := map[string]string{
		p("leaf-1.0"):    `Derive([("out","/nix/store/x","","")],[],[],"s","b",[],[])`,
		p("mid-2.0"):     `Derive([("out","/nix/store/x","","")],[("` + p("leaf-1.0") + `",["out"]),("` + p("bash-5.2") + `",["out"])],[],"s","b",[],[])`,
		p("root-system"): `Derive([("out","/nix/store/x","","")],[("` + p("mid-2.0") + `",["out"])],[],"s","b",[],[])`,
	}
	tr := NewLogTracker()
	tr.readDrv = func(path string) ([]byte, error) { return []byte(drvs[path]), nil }

	lines := []string{
		`@nix {"action":"msg","level":3,"msg":"these \u001b[35;1m3\u001b[0m derivations will be built:"}`,
		`@nix {"action":"msg","level":3,"msg":"  ` + p("leaf-1.0") + `"}`,
		`@nix {"action":"msg","level":3,"msg":"  ` + p("mid-2.0") + `"}`,
		`@nix {"action":"msg","level":3,"msg":"  ` + p("root-system") + `"}`,
	}
	for _, l := range lines {
		if ev, ok := tr.ParseEvent(l); ok {
			t.Fatalf("plan listing should not surface as a log line: %+v", ev)
		}
	}
	ev, ok := tr.ParseEvent(`@nix {"action":"start","id":5,"type":105,"fields":["` + p("leaf-1.0") + `","",1,1]}`)
	if !ok || ev.Graph == nil || len(ev.Graph.Nodes) != 3 {
		t.Fatalf("expected graph on first update, got %+v", ev.Graph)
	}
	byName := map[string][]int{}
	for _, n := range ev.Graph.Nodes {
		byName[n.Name] = n.Deps
	}
	// bash is already in the store, so the edge to it is dropped.
	if len(byName["mid-2.0"]) != 1 || len(byName["root-system"]) != 1 || len(byName["leaf-1.0"]) != 0 {
		t.Fatalf("unexpected edges: %v", byName)
	}
	if (*ev.Active)[0].Drv != p("leaf-1.0") {
		t.Fatalf("running build should carry its drv path: %+v", *ev.Active)
	}
	if ev, _ := tr.ParseEvent(`@nix {"action":"stop","id":5}`); ev.Graph != nil {
		t.Fatalf("graph should only be sent once")
	}
}

func TestResolveBinUsesCleanPath(t *testing.T) {
	dir := t.TempDir()
	bin := dir + "/fake-nix-tool"
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Parent PATH lacks the tool; CleanEnv appends it, as on a systemd-run unit.
	t.Setenv("PATH", "/nonexistent:"+dir)
	if got := ResolveBin("fake-nix-tool"); got != bin {
		t.Fatalf("ResolveBin = %q, want %q", got, bin)
	}
	if got := ResolveBin("/abs/nix"); got != "/abs/nix" {
		t.Fatalf("absolute paths must pass through, got %q", got)
	}
}

func TestBuildTimesEstimateAndFailures(t *testing.T) {
	path := t.TempDir() + "/build-times.json"
	bt := LoadBuildTimes(path)
	now := time.Unix(0, 0)
	tr := NewLogTracker().WithBuildTimes(bt)
	tr.now = func() time.Time { return now }
	p := func(n string) string { return "/nix/store/" + strings.Repeat("0", 32) + "-" + n + ".drv" }

	tr.ParseEvent(`@nix {"action":"start","id":1,"type":105,"fields":["` + p("stoker-638aff9") + `","",1,1]}`)
	tr.ParseEvent(`@nix {"action":"start","id":2,"type":105,"fields":["` + p("boom-1.0") + `","",1,1]}`)
	now = now.Add(12 * time.Second)
	tr.ParseEvent(`@nix {"action":"stop","id":1}`)
	tr.ParseEvent(`@nix {"action":"stop","id":2}`)
	// Nix reports the failure after the activity stops.
	tr.ParseEvent(`@nix {"action":"msg","level":0,"msg":"error: builder for '` + p("boom-1.0") + `' failed with exit code 3"}`)
	tr.CommitTimes()
	if err := bt.Save(); err != nil {
		t.Fatal(err)
	}

	reloaded := LoadBuildTimes(path)
	if got := reloaded.Estimate("boom-1.0"); got != 0 {
		t.Fatalf("failed builds must not be recorded, got %v", got)
	}
	// A new version of the same package falls back to its pname history.
	if got := reloaded.Estimate("stoker-bc45c6b"); got != 12*time.Second {
		t.Fatalf("pname fallback estimate = %v, want 12s", got)
	}

	tr2 := NewLogTracker().WithBuildTimes(reloaded)
	ev, _ := tr2.ParseEvent(`@nix {"action":"start","id":3,"type":105,"fields":["` + p("stoker-638aff9") + `","",1,1]}`)
	if (*ev.Active)[0].EstimateMS != 12000 {
		t.Fatalf("running build should carry its estimate: %+v", (*ev.Active)[0])
	}
}
