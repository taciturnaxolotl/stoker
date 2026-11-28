package nix

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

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
	return rest, ""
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
