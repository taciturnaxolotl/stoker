package nix

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// buildTimesKeep is how many past durations are kept per derivation, as in nom.
const buildTimesKeep = 10

// BuildTimes remembers how long derivations took to build so running builds
// can show nom's "(∅ 12s)" estimate. It is keyed by derivation name, with the
// version stripped as a fallback so a bumped package still finds its history.
type BuildTimes struct {
	path string

	mu    sync.Mutex
	times map[string][]int64 // name -> recent durations in ms, newest last
	dirty bool
}

// LoadBuildTimes reads the history at path; a missing or corrupt file starts empty.
func LoadBuildTimes(path string) *BuildTimes {
	bt := &BuildTimes{path: path, times: map[string][]int64{}}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &bt.times)
	}
	return bt
}

// Estimate returns the median past duration for name, or 0 if unknown.
func (b *BuildTimes) Estimate(name string) time.Duration {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	past := b.times[name]
	if len(past) == 0 {
		past = b.times[pnameKey(name)]
	}
	if len(past) == 0 {
		return 0
	}
	sorted := slices.Sorted(slices.Values(past))
	return time.Duration(sorted[len(sorted)/2]) * time.Millisecond
}

// Record adds a successful build's duration under both its name and its pname.
func (b *BuildTimes) Record(name string, d time.Duration) {
	if b == nil || d <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, key := range []string{name, pnameKey(name)} {
		b.times[key] = append(b.times[key], d.Milliseconds())
		if n := len(b.times[key]); n > buildTimesKeep {
			b.times[key] = b.times[key][n-buildTimesKeep:]
		}
	}
	b.dirty = true
}

// Save writes the history atomically if anything changed.
func (b *BuildTimes) Save() error {
	if b == nil || b.path == "" {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.dirty {
		return nil
	}
	data, err := json.Marshal(b.times)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(b.path), 0o755); err != nil {
		return err
	}
	tmp := b.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, b.path); err != nil {
		return err
	}
	b.dirty = false
	return nil
}

// pnameKey maps "stoker-bc45c6b" to "pname:stoker" so new versions reuse old timings.
func pnameKey(name string) string {
	pname, _ := splitNameVersion(name)
	return "pname:" + pname
}
