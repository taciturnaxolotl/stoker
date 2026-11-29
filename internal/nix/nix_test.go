package nix

import (
	"testing"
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

	heavy := append(drvs, "/nix/store/0123456789abcdfghijklmnpqrsvwxyz-rustc-1.85.0.drv")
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
	tr := NewLogTracker()

	// Real Nix internal-json emits actBuilds (104) as the parent for resProgress (105).
	tr.ParseEvent(`@nix {"action":"start","id":1,"type":104,"text":""}`)
	ev, ok := tr.ParseEvent(`@nix {"action":"result","id":1,"type":105,"fields":[1,4,1,0]}`)
	if !ok || ev.Stats == nil || ev.Stats.Done != 1 || ev.Stats.Expected != 4 || ev.Stats.Running != 1 {
		t.Fatalf("resProgress: ok=%v stats=%+v", ok, ev.Stats)
	}

	ev, ok = tr.ParseEvent(`@nix {"action":"start","id":10,"type":105,"fields":["/nix/store/0123456789abcdfghijklmnpqrsvwxyz-stoker-0.1.drv",""],"text":"building '/nix/store/0123456789abcdfghijklmnpqrsvwxyz-stoker-0.1.drv'"}`)
	if !ok || ev.Line != "↑ 1/4  building stoker-0.1" {
		t.Fatalf("start build: ok=%v line=%q", ok, ev.Line)
	}
	if ev.Active == nil || len(*ev.Active) != 1 || (*ev.Active)[0].Name != "stoker-0.1" {
		t.Fatalf("expected active build snapshot, got %+v", ev.Active)
	}

	ev, ok = tr.ParseEvent(`@nix {"action":"result","id":10,"type":104,"fields":["buildPhase"]}`)
	if !ok || ev.Line != "↑ 1/4  building stoker-0.1 (buildPhase)" {
		t.Fatalf("setPhase: ok=%v line=%q", ok, ev.Line)
	}
	if ev.Active == nil || len(*ev.Active) != 1 || (*ev.Active)[0].Phase != "buildPhase" {
		t.Fatalf("expected buildPhase in active snapshot, got %+v", ev.Active)
	}

	if _, ok := tr.ParseEvent(`@nix {"action":"result","id":10,"type":101,"fields":["noisy compiler output"]}`); ok {
		t.Fatalf("expected raw build log line to be suppressed")
	}

	ev, ok = tr.ParseEvent(`@nix {"action":"stop","id":10}`)
	if !ok || ev.Active == nil || len(*ev.Active) != 0 {
		t.Fatalf("expected stop to emit empty active snapshot, got ok=%v active=%+v", ok, ev.Active)
	}

	if tr.BuiltCount() != 1 {
		t.Fatalf("BuiltCount = %d, want 1", tr.BuiltCount())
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
