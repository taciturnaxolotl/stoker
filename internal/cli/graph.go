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

// formatGraphRows draws the build's dependency graph the way nom does:
// upside down, so the system closure sits at the bottom and the work it waits
// on hangs above it. Running and failed builds and everything between them and
// a root are always shown; remaining space goes to their nearest neighbours.
func formatGraphRows(np *nodeProgress, maxRows int, now time.Time) []string {
	g := np.graph
	n := len(g.Nodes)
	if n == 0 {
		return nil
	}

	running := map[string]protocol.ActiveBuild{}
	for _, a := range np.active {
		if a.Kind == "build" && a.Status == "" && a.Drv != "" {
			running[a.Drv] = a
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

	visible := make([]bool, n)
	count := 0
	show := func(i int) {
		if !visible[i] {
			visible[i] = true
			count++
		}
	}
	var withAncestors func(i int)
	withAncestors = func(i int) {
		if visible[i] {
			return
		}
		show(i)
		for _, p := range parents[i] {
			withAncestors(p)
		}
	}
	var roots []int
	for i := range n {
		if len(parents[i]) == 0 {
			roots = append(roots, i)
		}
	}
	for i := range n {
		if state[i] == drvRunning || state[i] == drvFailed {
			withAncestors(i)
		}
	}
	for _, r := range roots {
		show(r)
	}
	// Fill spare rows breadth-first from what is already shown, most urgent first.
	for frontier := true; frontier && count < maxRows; {
		frontier = false
		var next []int
		for i := range n {
			if !visible[i] {
				continue
			}
			for _, d := range g.Nodes[i].Deps {
				if !visible[d] {
					next = append(next, d)
				}
			}
		}
		slices.SortFunc(next, func(a, b int) int {
			return cmp.Or(cmp.Compare(state[b], state[a]), cmp.Compare(g.Nodes[a].Name, g.Nodes[b].Name))
		})
		for _, d := range next {
			if count >= maxRows {
				break
			}
			if !visible[d] {
				show(d)
				frontier = true
			}
		}
	}

	// waiting counts every unfinished transitive dependency, like nom's "waiting for".
	waiting := func(i int) (run, plan, fail int) {
		seen := map[int]bool{}
		stack := slices.Clone(g.Nodes[i].Deps)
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
		return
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
		run, plan, fail := waiting(i)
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
		if len(parts) > 0 {
			s += styleDim.Render(" waiting for ") + strings.Join(parts, " ")
		}
		return s
	}

	// Give every visible node a single parent, the shallowest one (breadth
	// first from the roots), so shared dependencies appear once.
	slices.SortFunc(roots, func(a, b int) int { return cmp.Compare(g.Nodes[a].Name, g.Nodes[b].Name) })
	kids := make([][]int, n)
	claimed := make([]bool, n)
	queue := slices.Clone(roots)
	for _, r := range roots {
		claimed[r] = true
	}
	for len(queue) > 0 {
		i := queue[0]
		queue = queue[1:]
		for _, d := range g.Nodes[i].Deps {
			if visible[d] && !claimed[d] {
				claimed[d] = true
				kids[i] = append(kids[i], d)
				queue = append(queue, d)
			}
		}
		slices.SortFunc(kids[i], func(a, b int) int {
			return cmp.Or(cmp.Compare(state[a], state[b]), cmp.Compare(g.Nodes[a].Name, g.Nodes[b].Name))
		})
	}

	// Lay the forest out top-down, then flip it so roots land at the bottom.
	type row struct{ prefix, conn, label string }
	var rows []row
	var walk func(i int, prefix, conn, childPrefix string)
	walk = func(i int, prefix, conn, childPrefix string) {
		rows = append(rows, row{prefix, conn, label(i)})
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
	if len(rows) > maxRows {
		hidden := len(rows) - maxRows
		rows = rows[hidden:]
		rows = append([]row{{label: styleDim.Render(fmt.Sprintf("… +%d more", hidden))}}, rows...)
	}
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
