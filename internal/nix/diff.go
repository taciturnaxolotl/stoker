package nix

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

// PathInfo holds one store path, its NAR size, and its direct references from
// `nix path-info -r -s --json`.
type PathInfo struct {
	Path       string   `json:"path"`
	NarSize    int64    `json:"narSize"`
	References []string `json:"references,omitempty"`
}

// ParsePathInfoJSON supports both Nix <2.19 / Lix JSON arrays and Nix >=2.19 JSON maps.
func ParsePathInfoJSON(data []byte) ([]PathInfo, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if trimmed[0] == '[' {
		var list []PathInfo
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return nil, fmt.Errorf("decode path-info array: %w", err)
		}
		return list, nil
	}
	var m map[string]struct {
		NarSize    int64    `json:"narSize"`
		References []string `json:"references"`
	}
	if err := json.Unmarshal(trimmed, &m); err != nil {
		return nil, fmt.Errorf("decode path-info map: %w", err)
	}
	out := make([]PathInfo, 0, len(m))
	for p, entry := range m {
		out = append(out, PathInfo{Path: p, NarSize: entry.NarSize, References: entry.References})
	}
	return out, nil
}

// dix thresholds: per-package size deltas at or below sizeNoise are not shown,
// and packages whose versions did not change are only listed from sizeShow up.
const (
	sizeNoise = 8 * 1024
	sizeShow  = 1024 * 1024
)

type pkgSide struct {
	versions map[string]int
	size     int64
	selected bool
}

// indexClosure groups a closure by package name. Packages directly referenced
// by the system's `system-path` (environment.systemPackages) are "selected",
// matching dix.
func indexClosure(info []PathInfo) map[string]*pkgSide {
	selected := map[string]bool{}
	for _, p := range info {
		if name, _ := SplitStoreName(p.Path); name != "system-path" {
			continue
		}
		for _, ref := range p.References {
			if ref == p.Path {
				continue
			}
			if !strings.HasPrefix(ref, "/") {
				ref = "/nix/store/" + ref
			}
			if n, _ := SplitStoreName(ref); n != "" {
				selected[n] = true
			}
		}
	}
	out := make(map[string]*pkgSide)
	seen := make(map[string]struct{}, len(info))
	for _, p := range info {
		if _, dup := seen[p.Path]; dup {
			continue
		}
		seen[p.Path] = struct{}{}
		name, ver := SplitStoreName(p.Path)
		if name == "" {
			continue
		}
		side := out[name]
		if side == nil {
			side = &pkgSide{versions: map[string]int{}, selected: selected[name]}
			out[name] = side
		}
		side.versions[ver]++
		side.size += p.NarSize
	}
	return out
}

func pathTotals(info []PathInfo) (map[string]struct{}, int64) {
	set := make(map[string]struct{}, len(info))
	var bytes int64
	for _, p := range info {
		if _, dup := set[p.Path]; !dup {
			set[p.Path] = struct{}{}
			bytes += p.NarSize
		}
	}
	return set, bytes
}

// ComputeClosureDiffWithSizes compares two closures dix-style: per-package
// version changes with upgrade/downgrade classification, selection markers,
// per-package size deltas, and closure path/size totals.
func ComputeClosureDiffWithSizes(fromInfo, toInfo []PathInfo) *protocol.ClosureDiff {
	diff := &protocol.ClosureDiff{}
	fromSet, fromBytes := pathTotals(fromInfo)
	toSet, toBytes := pathTotals(toInfo)
	diff.FromPaths, diff.ToPaths = len(fromSet), len(toSet)
	diff.FromBytes, diff.ToBytes = fromBytes, toBytes
	for p := range toSet {
		if _, ok := fromSet[p]; !ok {
			diff.AddedPaths++
		}
	}
	for p := range fromSet {
		if _, ok := toSet[p]; !ok {
			diff.RemovedPaths++
		}
	}

	fromPkgs, toPkgs := indexClosure(fromInfo), indexClosure(toInfo)
	names := make(map[string]struct{}, len(fromPkgs)+len(toPkgs))
	for n := range fromPkgs {
		names[n] = struct{}{}
	}
	for n := range toPkgs {
		names[n] = struct{}{}
	}

	for name := range names {
		old, cur := fromPkgs[name], toPkgs[name]
		pc := protocol.PackageChange{Name: name, Selection: selection(old, cur)}
		switch {
		case old == nil:
			pc.Status = "added"
			pc.SizeDelta = cur.size
			for _, v := range sortedVersions(cur.versions) {
				pc.Versions = append(pc.Versions, protocol.VersionDiff{New: v, NewCount: cur.versions[v]})
			}
			pc.NewVersion = joinVersions(cur.versions)
			diff.Added = append(diff.Added, pc)
		case cur == nil:
			pc.Status = "removed"
			pc.SizeDelta = -old.size
			for _, v := range sortedVersions(old.versions) {
				pc.Versions = append(pc.Versions, protocol.VersionDiff{Old: v, OldCount: old.versions[v]})
			}
			pc.OldVersion = joinVersions(old.versions)
			diff.Removed = append(diff.Removed, pc)
		default:
			pc.SizeDelta = cur.size - old.size
			pc.Versions, pc.Omitted = matchVersions(old.versions, cur.versions)
			absDelta := max(pc.SizeDelta, -pc.SizeDelta)
			// Only the number of copies changed (e.g. a second system closure
			// left the store): that is size, not a version change.
			if !slices.ContainsFunc(pc.Versions, func(v protocol.VersionDiff) bool { return v.Old != v.New }) {
				pc.Versions, pc.Omitted = nil, false
			}
			if len(pc.Versions) == 0 {
				if absDelta >= sizeShow {
					pc.Status = "changed"
					diff.Updated = append(diff.Updated, pc)
				} else if absDelta > sizeNoise {
					diff.Hidden++
				}
				continue
			}
			pc.Status = changeStatus(pc.Versions)
			pc.OldVersion, pc.NewVersion = joinVersions(old.versions), joinVersions(cur.versions)
			diff.Updated = append(diff.Updated, pc)
		}
	}

	byName := func(a, b protocol.PackageChange) int { return strings.Compare(a.Name, b.Name) }
	slices.SortFunc(diff.Added, byName)
	slices.SortFunc(diff.Removed, byName)
	slices.SortFunc(diff.Updated, byName)
	diff.Summary = formatDiffSummary(diff)
	return diff
}

// ComputeClosureDiff compares two lists of store paths without size information.
func ComputeClosureDiff(fromPaths, toPaths []string) *protocol.ClosureDiff {
	toInfo := func(paths []string) []PathInfo {
		out := make([]PathInfo, len(paths))
		for i, p := range paths {
			out[i] = PathInfo{Path: p}
		}
		return out
	}
	return ComputeClosureDiffWithSizes(toInfo(fromPaths), toInfo(toPaths))
}

func selection(old, cur *pkgSide) string {
	wasSel, isSel := old != nil && old.selected, cur != nil && cur.selected
	switch {
	case old == nil || cur == nil:
		if wasSel || isSel {
			return "selected"
		}
		return "unselected"
	case wasSel && isSel:
		return "selected"
	case isSel:
		return "newly_selected"
	case wasSel:
		return "newly_unselected"
	default:
		return "unselected"
	}
}

func sortedVersions(m map[string]int) []string {
	vs := make([]string, 0, len(m))
	for v := range m {
		vs = append(vs, v)
	}
	slices.SortFunc(vs, CompareVersions)
	return vs
}

func joinVersions(m map[string]int) string {
	return strings.Join(sortedVersions(m), ", ")
}

// matchVersions pairs versions that exist only on one side (in version order)
// and records count-only changes. omitted reports identical shared versions.
func matchVersions(old, cur map[string]int) (diffs []protocol.VersionDiff, omitted bool) {
	var oldOnly, newOnly, amount []string
	for _, v := range sortedVersions(old) {
		n, ok := cur[v]
		switch {
		case !ok:
			oldOnly = append(oldOnly, v)
		case n != old[v]:
			amount = append(amount, v)
		default:
			omitted = true
		}
	}
	for _, v := range sortedVersions(cur) {
		if _, ok := old[v]; !ok {
			newOnly = append(newOnly, v)
		}
	}
	for i := range max(len(oldOnly), len(newOnly)) {
		var d protocol.VersionDiff
		if i < len(oldOnly) {
			d.Old, d.OldCount = oldOnly[i], old[oldOnly[i]]
		}
		if i < len(newOnly) {
			d.New, d.NewCount = newOnly[i], cur[newOnly[i]]
		}
		diffs = append(diffs, d)
	}
	for _, v := range amount {
		diffs = append(diffs, protocol.VersionDiff{Old: v, New: v, OldCount: old[v], NewCount: cur[v]})
	}
	if len(diffs) == 0 {
		omitted = false
	}
	return diffs, omitted
}

func changeStatus(diffs []protocol.VersionDiff) string {
	var up, down bool
	for _, d := range diffs {
		switch {
		case d.OldCount == 0:
			up = true
		case d.NewCount == 0:
			down = true
		case d.Old != d.New:
			if ord, ok := versionOrdering(d.Old, d.New); ok {
				up = up || ord < 0
				down = down || ord > 0
			}
		}
	}
	switch {
	case up && down:
		return "mixed"
	case up:
		return "upgraded"
	case down:
		return "downgraded"
	default:
		return "changed"
	}
}

// SplitStoreName splits "/nix/store/<32hash>-foo-bar-1.2.3" into ("foo-bar", "1.2.3").
func SplitStoreName(storePath string) (string, string) {
	base := filepath.Base(storePath)
	if len(base) <= 33 || base[32] != '-' {
		return "", ""
	}
	return splitNameVersion(base[33:])
}

// splitNameVersion splits "foo-bar-1.2.3" into ("foo-bar", "1.2.3").
func splitNameVersion(rest string) (string, string) {
	for i := 0; i < len(rest)-1; i++ {
		if rest[i] == '-' && rest[i+1] >= '0' && rest[i+1] <= '9' {
			return rest[:i], rest[i+1:]
		}
	}
	// Also treat trailing 7..40 char lowercase hex git revs (with at least one digit) as versions.
	if idx := strings.LastIndexByte(rest, '-'); idx > 0 {
		if isHexGitRev(rest[idx+1:]) {
			return rest[:idx], rest[idx+1:]
		}
	}
	return rest, ""
}

func isHexGitRev(s string) bool {
	if len(s) < 7 || len(s) > 40 {
		return false
	}
	hasDigit := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			hasDigit = true
		case c >= 'a' && c <= 'f':
		default:
			return false
		}
	}
	return hasDigit
}

func formatDiffSummary(d *protocol.ClosureDiff) string {
	var parts []string
	for i, u := range d.Updated {
		if i >= 5 {
			parts = append(parts, fmt.Sprintf("... +%d more changed", len(d.Updated)-i))
			break
		}
		if u.OldVersion == "" && u.NewVersion == "" {
			parts = append(parts, u.Name)
			continue
		}
		parts = append(parts, fmt.Sprintf("%s: %s -> %s", u.Name, u.OldVersion, u.NewVersion))
	}
	if len(parts) == 0 && len(d.Added) == 0 && len(d.Removed) == 0 {
		return "closure packages unchanged (config/wrapper diff only)"
	}
	if len(parts) == 0 {
		return fmt.Sprintf("+%d added, -%d removed", len(d.Added), len(d.Removed))
	}
	return fmt.Sprintf("+%d -%d ~%d (%s)", len(d.Added), len(d.Removed), len(d.Updated), strings.Join(parts, ", "))
}
