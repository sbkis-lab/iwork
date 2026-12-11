package main

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

type shapeNode struct {
	ID       int64
	Title    string
	Repos    []string
	Model    string
	After    []int64
	Critical bool
}

type planShape struct {
	Waves    [][]shapeNode
	Chain    []int64
	Steps    int
	Parallel int
}

// Summary is the plan's shape in one line.
func (p planShape) Summary() string {
	if p.Steps == 0 {
		return ""
	}
	out := []string{plural(p.Steps, "step") + " in " + plural(len(p.Waves), "wave")}
	if len(p.Chain) > 1 {
		ids := make([]string, len(p.Chain))
		for i, id := range p.Chain {
			ids[i] = strconv.FormatInt(id, 10)
		}
		out = append(out, "longest chain "+strings.Join(ids, " → "))
	}
	if p.Parallel > 0 {
		out = append(out, fmt.Sprintf("%d run in parallel", p.Parallel))
	} else if p.Steps > 1 {
		out = append(out, "none run in parallel")
	}
	return strings.Join(out, " · ")
}

// shapeOf lays steps out in waves: a step's wave is one more than the latest
// wave among the steps it follows. Only dependencies on other steps count; a
// todo, task or plan is outside the plan's own order. A dependency that
// would close a cycle is ignored, so a bad edit cannot hang the page.
func shapeOf(steps []planStepRow, display func(planStepRow) string) planShape {
	byID := map[int64]planStepRow{}
	for _, st := range steps {
		byID[st.ID] = st
	}
	deps := map[int64][]int64{}
	for _, st := range steps {
		for _, e := range st.DependsOn {
			if e.Kind != "step" || e.Gone {
				continue
			}
			id, err := strconv.ParseInt(e.ID, 10, 64)
			if _, ok := byID[id]; err == nil && ok && id != st.ID && !slices.Contains(deps[st.ID], id) {
				deps[st.ID] = append(deps[st.ID], id)
			}
		}
	}
	wave := map[int64]int{}
	onPath := map[int64]bool{}
	var walk func(id int64) int
	walk = func(id int64) int {
		if w, ok := wave[id]; ok {
			return w
		}
		onPath[id] = true
		w := 1
		kept := deps[id][:0:0]
		for _, d := range deps[id] {
			if onPath[d] {
				continue
			}
			kept = append(kept, d)
			w = max(w, 1+walk(d))
		}
		deps[id] = kept
		onPath[id] = false
		wave[id] = w
		return w
	}
	var shape planShape
	shape.Steps = len(steps)
	for _, st := range steps {
		if w := walk(st.ID); w > len(shape.Waves) {
			shape.Waves = append(shape.Waves, make([][]shapeNode, w-len(shape.Waves))...)
		}
	}
	// The chain ends at the deepest step and walks back through a dependency
	// one wave earlier at each link.
	var end int64
	for _, st := range steps {
		if end == 0 || wave[st.ID] > wave[end] {
			end = st.ID
		}
	}
	for id := end; id != 0; {
		shape.Chain = append(shape.Chain, id)
		var prev int64
		for _, d := range deps[id] {
			if prev == 0 || wave[d] > wave[prev] || wave[d] == wave[prev] && d < prev {
				prev = d
			}
		}
		id = prev
	}
	slices.Reverse(shape.Chain)
	for _, st := range steps {
		n := shapeNode{ID: st.ID, Title: display(st), Repos: st.Repos, Model: modelName(st.Model), After: deps[st.ID], Critical: len(shape.Chain) > 1 && slices.Contains(shape.Chain, st.ID)}
		shape.Waves[wave[st.ID]-1] = append(shape.Waves[wave[st.ID]-1], n)
	}
	for _, w := range shape.Waves {
		if len(w) > 1 {
			shape.Parallel += len(w)
		}
	}
	return shape
}

// stepTitle drops a leading "repo: " the row already shows as a chip.
func stepTitle(st PlanStep) string {
	for _, r := range st.Repos {
		if t, ok := strings.CutPrefix(st.Title, r+": "); ok && t != "" {
			return t
		}
	}
	return st.Title
}

// usualAgentType is the type most steps run as; only a step that differs from
// it gets a chip. Ties go to the one met first.
func usualAgentType(steps []PlanStep) string {
	count := map[string]int{}
	best := ""
	for _, st := range steps {
		count[st.AgentType]++
		if count[st.AgentType] > count[best] {
			best = st.AgentType
		}
	}
	return best
}
