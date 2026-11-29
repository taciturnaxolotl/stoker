package nix

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"tangled.org/dunkirk.sh/stoker/internal/protocol"
)

// parseInputDrvs extracts the input derivation paths from a .drv file in
// Nix's ATerm format: Derive([outputs],[("/nix/store/x.drv",["out"]),...],...).
// Like nix-output-monitor, we read the file directly instead of shelling out.
func parseInputDrvs(aterm string) ([]string, error) {
	rest, ok := strings.CutPrefix(aterm, "Derive(")
	if !ok {
		// Dynamic-derivation format: DrvWithVersion("xp-dyn-drv",[outputs],[inputs],...)
		if rest, ok = strings.CutPrefix(aterm, "DrvWithVersion("); !ok {
			return nil, fmt.Errorf("not an ATerm derivation")
		}
		end, err := skipString(rest, 0)
		if err != nil {
			return nil, err
		}
		rest = strings.TrimPrefix(rest[end:], ",")
	}
	// Skip the outputs list.
	end, err := skipBalanced(rest, 0)
	if err != nil {
		return nil, err
	}
	rest = strings.TrimPrefix(rest[end:], ",")
	if !strings.HasPrefix(rest, "[") {
		return nil, fmt.Errorf("missing inputDrvs list")
	}
	listEnd, err := skipBalanced(rest, 0)
	if err != nil {
		return nil, err
	}
	list := rest[1 : listEnd-1]

	// Each entry is a tuple whose first element is the drv path.
	var out []string
	depth := 0
	for i := 0; i < len(list); i++ {
		switch list[i] {
		case '(', '[':
			depth++
			if list[i] == '(' && depth == 1 && i+1 < len(list) && list[i+1] == '"' {
				e, err := skipString(list, i+1)
				if err != nil {
					return nil, err
				}
				out = append(out, list[i+2:e-1])
				i = e - 1
			}
		case ')', ']':
			depth--
		case '"':
			e, err := skipString(list, i)
			if err != nil {
				return nil, err
			}
			i = e - 1
		}
	}
	return out, nil
}

// skipString returns the index just past the quoted string starting at s[i].
func skipString(s string, i int) (int, error) {
	if i >= len(s) || s[i] != '"' {
		return 0, fmt.Errorf("expected string at %d", i)
	}
	for j := i + 1; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case '"':
			return j + 1, nil
		}
	}
	return 0, fmt.Errorf("unterminated string")
}

// skipBalanced returns the index just past the bracketed list or tuple starting at s[i].
func skipBalanced(s string, i int) (int, error) {
	depth := 0
	for j := i; j < len(s); j++ {
		switch s[j] {
		case '[', '(':
			depth++
		case ']', ')':
			depth--
			if depth == 0 {
				return j + 1, nil
			}
		case '"':
			e, err := skipString(s, j)
			if err != nil {
				return 0, err
			}
			j = e - 1
		}
	}
	return 0, fmt.Errorf("unbalanced brackets")
}

// buildGraph links the planned derivations by reading their .drv files.
// Edges only connect planned derivations: anything already in the store
// needs no work and is left out, as in nom.
func buildGraph(planned []string, readFile func(string) ([]byte, error)) *protocol.BuildGraph {
	if len(planned) == 0 {
		return nil
	}
	index := make(map[string]int, len(planned))
	g := &protocol.BuildGraph{Nodes: make([]protocol.GraphNode, len(planned))}
	for i, drv := range planned {
		index[drv] = i
		g.Nodes[i] = protocol.GraphNode{Drv: drv, Name: shortDrvLabel(drv)}
	}
	for i, drv := range planned {
		data, err := readFile(drv)
		if err != nil {
			continue
		}
		inputs, err := parseInputDrvs(string(data))
		if err != nil {
			continue
		}
		for _, in := range inputs {
			if j, ok := index[in]; ok && j != i {
				g.Nodes[i].Deps = append(g.Nodes[i].Deps, j)
			}
		}
		slices.Sort(g.Nodes[i].Deps)
	}
	return g
}

func defaultReadDrv(path string) ([]byte, error) {
	if err := ValidateDrvPath(path); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}
