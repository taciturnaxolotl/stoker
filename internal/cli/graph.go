package cli

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

type drvState int

const (
	drvPlanned drvState = iota
	drvDone
	drvFailed
	drvRunning
)

// noteDrvStates remembers the latest known state of every derivation seen in
// an activity snapshot. Snapshots only carry the few most recent finished
// builds, so done and failed states are kept for the life of the deploy.
func (np *nodeProgress) noteDrvStates(active []protocol.ActiveBuild) {
	if np.drvs == nil {
		np.drvs = map[string]protocol.ActiveBuild{}
	}
	for _, a := range active {
		if a.Kind != "build" || a.Drv == "" {
			continue
		}
		if prev, ok := np.drvs[a.Drv]; ok && prev.Status != "" && a.Status == "" {
			continue
		}
		np.drvs[a.Drv] = a
	}
}

// formatGraphRows draws the build graph like nom: roots at the bottom, with
// the work they wait on above. Selection follows nh's renderer (rom): running
// and failed builds first, each with its path to a root when rows allow, then
// recent builds and planned builds that can start next.
func formatGraphRows(np *nodeProgress, maxRows int, now time.Time) []string {
	g := np.graph
	n := len(g.Nodes)
	if n == 0 || maxRows <= 0 {
		return nil
	}

	running := map[string]protocol.ActiveBuild{}
	recent := map[string]bool{}
	for _, a := range np.active {
		switch {
		case a.Kind != "build" || a.Drv == "":
		case a.Status == "":
			running[a.Drv] = a
		default:
			recent[a.Drv] = true
		}
	}
	state := make([]drvState, n)
	for i, node := range g.Nodes {
		switch {
		case running[node.Drv].Drv != "":
			state[i] = drvRunning
		case np.drvs[node.Drv].Status == "failed":
			state[i] = drvFailed
		case np.drvs[node.Drv].Status == "done":
			state[i] = drvDone
		}
	}
	parents := make([][]int, n)
	for i, node := range g.Nodes {
		for _, d := range node.Deps {
			parents[d] = append(parents[d], i)
		}
	}

	shown := make([]bool, n)
	remaining := maxRows
	take := func(ids ...int) bool {
		var fresh []int
		for _, i := range ids {
			if !shown[i] && !slices.Contains(fresh, i) {
				fresh = append(fresh, i)
			}
		}
		if len(fresh) > remaining {
			return false
		}
		for _, i := range fresh {
			shown[i] = true
		}
		remaining -= len(fresh)
		return true
	}

	byName := func(a, b int) int { return cmp.Compare(g.Nodes[a].Name, g.Nodes[b].Name) }
	var focus []int
	for i := range n {
		if state[i] == drvRunning || state[i] == drvFailed {
			focus = append(focus, i)
		}
	}
	slices.SortFunc(focus, func(a, b int) int { return cmp.Or(cmp.Compare(state[b], state[a]), byName(a, b)) })

	// Every focused build first, alone; then its path to a root if it fits.
	for _, i := range focus {
		take(i)
	}
	for _, i := range focus {
		path := shortestPathUp(i, parents)
		// A whole path if it fits, else at least its root for orientation.
		if !take(path...) {
			take(path[0])
		}
	}
	// Then recently finished builds and the planned builds that can start next.
	var extra []int
	for i := range n {
		ready := state[i] == drvPlanned && !slices.ContainsFunc(g.Nodes[i].Deps, func(d int) bool {
			return state[d] == drvPlanned || state[d] == drvFailed
		})
		if recent[g.Nodes[i].Drv] || ready {
			extra = append(extra, i)
		}
	}
	slices.SortFunc(extra, func(a, b int) int { return cmp.Or(cmp.Compare(state[b], state[a]), byName(a, b)) })
	for _, i := range extra {
		take(i)
	}
	// Spare rows reconnect what is shown: parents of shown rows, nearest first.
	var queue []int
	for i := range n {
		if shown[i] {
			queue = append(queue, i)
		}
	}
	for len(queue) > 0 && remaining > 0 {
		i := queue[0]
		queue = queue[1:]
		for _, p := range parents[i] {
			if !shown[p] && take(p) {
				queue = append(queue, p)
			}
		}
	}
	if !slices.Contains(shown, true) {
		// Nothing has started yet: show the roots.
		for i := range n {
			if len(parents[i]) == 0 {
				take(i)
			}
		}
	}

	// Hang each shown row off its nearest shown ancestor; orphans become roots.
	kids := make([][]int, n)
	var roots []int
	for i := range n {
		if !shown[i] {
			continue
		}
		if p := nearestShown(i, parents, shown); p >= 0 {
			kids[p] = append(kids[p], i)
		} else {
			roots = append(roots, i)
		}
	}
	rowOrder := func(a, b int) int { return cmp.Or(cmp.Compare(state[b], state[a]), byName(a, b)) }
	slices.SortFunc(roots, func(a, b int) int {
		// Real roots (the system) before builds that are only roots on screen.
		return cmp.Or(cmp.Compare(min(len(parents[a]), 1), min(len(parents[b]), 1)), rowOrder(a, b))
	})

	// waiting counts the unfinished builds beneath i, like nom's "waiting for".
	waiting := func(i int) string {
		seen := map[int]bool{}
		stack := slices.Clone(g.Nodes[i].Deps)
		var run, plan, fail int
		for len(stack) > 0 {
			d := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[d] {
				continue
			}
			seen[d] = true
			switch state[d] {
			case drvRunning:
				run++
			case drvPlanned:
				plan++
			case drvFailed:
				fail++
			}
			stack = append(stack, g.Nodes[d].Deps...)
		}
		var parts []string
		if fail > 0 {
			parts = append(parts, styleErr.Render(fmt.Sprintf("%d %s", fail, glyphWarn)))
		}
		if run > 0 {
			parts = append(parts, styleRunning.Render(fmt.Sprintf("%d %s", run, glyphRunning)))
		}
		if plan > 0 {
			parts = append(parts, stylePlanned.Render(fmt.Sprintf("%d %s", plan, glyphPlanned)))
		}
		if len(parts) == 0 {
			return ""
		}
		return styleDim.Render(" waiting for ") + strings.Join(parts, " ")
	}
	label := func(i int) string {
		node := g.Nodes[i]
		switch state[i] {
		case drvRunning:
			a := running[node.Drv]
			return formatActivity(a, time.Duration(a.ElapsedMS)*time.Millisecond+now.Sub(np.activeAt))
		case drvFailed, drvDone:
			a := np.drvs[node.Drv]
			return formatActivity(a, time.Duration(a.ElapsedMS)*time.Millisecond)
		}
		s := stylePlanned.Render(glyphPlanned + " " + node.Name)
		if len(kids[i]) == 0 {
			// Only leaves summarise what they wait on; inner rows show it below them.
			s += waiting(i)
		}
		return s
	}

	// Lay the forest out top-down, then flip it like nom so roots sit at the bottom.
	type row struct{ prefix, conn, label string }
	var rows []row
	var walk func(i int, prefix, conn, childPrefix string)
	walk = func(i int, prefix, conn, childPrefix string) {
		rows = append(rows, row{prefix, conn, label(i)})
		slices.SortFunc(kids[i], rowOrder)
		for k, d := range kids[i] {
			c, cp := "├─ ", "│  "
			if k == len(kids[i])-1 {
				c, cp = "└─ ", "   "
			}
			walk(d, childPrefix, c, childPrefix+cp)
		}
	}
	for _, r := range roots {
		walk(r, "", "", "")
	}
	slices.Reverse(rows)
	out := make([]string, len(rows))
	for i, r := range rows {
		conn := r.conn
		if conn == "└─ " {
			conn = "┌─ "
		}
		out[i] = frameStyle.Render(r.prefix+conn) + r.label
	}
	return out
}

// shortestPathUp returns the shortest path from a root down to i, root first.
func shortestPathUp(i int, parents [][]int) []int {
	prev := map[int]int{i: -1}
	queue := []int{i}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if len(parents[cur]) == 0 {
			var path []int
			for p := cur; p != -1; p = prev[p] {
				path = append(path, p)
			}
			return path
		}
		for _, p := range parents[cur] {
			if _, seen := prev[p]; !seen {
				prev[p] = cur
				queue = append(queue, p)
			}
		}
	}
	return []int{i}
}

// nearestShown walks up from i breadth-first and returns the closest visible
// ancestor, or -1 if none is shown.
func nearestShown(i int, parents [][]int, visible []bool) int {
	seen := map[int]bool{i: true}
	queue := slices.Clone(parents[i])
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		if seen[p] {
			continue
		}
		seen[p] = true
		if visible[p] {
			return p
		}
		queue = append(queue, parents[p]...)
	}
	return -1
}
