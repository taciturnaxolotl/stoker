package nix

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

// PathInfo holds one store path and its NAR size from `nix path-info -r -s --json`.
type PathInfo struct {
	Path    string `json:"path"`
	NarSize int64  `json:"narSize"`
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
		NarSize int64 `json:"narSize"`
	}
	if err := json.Unmarshal(trimmed, &m); err != nil {
		return nil, fmt.Errorf("decode path-info map: %w", err)
	}
	out := make([]PathInfo, 0, len(m))
	for p, entry := range m {
		out = append(out, PathInfo{Path: p, NarSize: entry.NarSize})
	}
	return out, nil
}

// ComputeClosureDiffWithSizes compares two closures including path counts and NAR sizes.
func ComputeClosureDiffWithSizes(fromInfo, toInfo []PathInfo) *protocol.ClosureDiff {
	fromPaths := make([]string, len(fromInfo))
	fromSet := make(map[string]struct{}, len(fromInfo))
	var fromBytes int64
	for i, p := range fromInfo {
		fromPaths[i] = p.Path
		fromSet[p.Path] = struct{}{}
		fromBytes += p.NarSize
	}

	toPaths := make([]string, len(toInfo))
	toSet := make(map[string]struct{}, len(toInfo))
	var toBytes int64
	for i, p := range toInfo {
		toPaths[i] = p.Path
		toSet[p.Path] = struct{}{}
		toBytes += p.NarSize
	}

	diff := ComputeClosureDiff(fromPaths, toPaths)
	diff.FromPaths = len(fromSet)
	diff.ToPaths = len(toSet)
	diff.FromBytes = fromBytes
	diff.ToBytes = toBytes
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
	return diff
}

// ComputeClosureDiff compares two lists of store paths into added/removed/updated packages.
func ComputeClosureDiff(fromPaths, toPaths []string) *protocol.ClosureDiff {
	fromPkgs := indexPackages(fromPaths)
	toPkgs := indexPackages(toPaths)

	diff := &protocol.ClosureDiff{}

	for name, toVersions := range toPkgs {
		fromVersions, existed := fromPkgs[name]
		if !existed {
			diff.Added = append(diff.Added, protocol.PackageChange{
				Name:       name,
				NewVersion: strings.Join(toVersions, ", "),
			})
			continue
		}
		oldStr := strings.Join(fromVersions, ", ")
		newStr := strings.Join(toVersions, ", ")
		if oldStr != newStr {
			diff.Updated = append(diff.Updated, protocol.PackageChange{
				Name:       name,
				OldVersion: oldStr,
				NewVersion: newStr,
			})
		}
	}
	for name, fromVersions := range fromPkgs {
		if _, exists := toPkgs[name]; !exists {
			diff.Removed = append(diff.Removed, protocol.PackageChange{
				Name:       name,
				OldVersion: strings.Join(fromVersions, ", "),
			})
		}
	}

	sort.Slice(diff.Added, func(i, j int) bool { return diff.Added[i].Name < diff.Added[j].Name })
	sort.Slice(diff.Removed, func(i, j int) bool { return diff.Removed[i].Name < diff.Removed[j].Name })
	sort.Slice(diff.Updated, func(i, j int) bool { return diff.Updated[i].Name < diff.Updated[j].Name })

	diff.Summary = formatDiffSummary(diff)
	return diff
}

func indexPackages(paths []string) map[string][]string {
	sets := make(map[string]map[string]struct{})
	for _, p := range paths {
		name, ver := SplitStoreName(p)
		if name == "" {
			continue
		}
		if sets[name] == nil {
			sets[name] = make(map[string]struct{})
		}
		sets[name][ver] = struct{}{}
	}
	out := make(map[string][]string, len(sets))
	for name, vset := range sets {
		vers := make([]string, 0, len(vset))
		for v := range vset {
			vers = append(vers, v)
		}
		sort.Strings(vers)
		out[name] = vers
	}
	return out
}

// SplitStoreName splits "/nix/store/<32hash>-foo-bar-1.2.3" into ("foo-bar", "1.2.3").
func SplitStoreName(storePath string) (string, string) {
	base := filepath.Base(storePath)
	if len(base) <= 33 || base[32] != '-' {
		return "", ""
	}
	rest := base[33:]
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
			parts = append(parts, fmt.Sprintf("... +%d more updated", len(d.Updated)-i))
			break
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
