package main

import (
	"reflect"
	"strconv"
	"testing"
)

func shapeSteps(deps map[int64][]string) []planStepRow {
	var rows []planStepRow
	for id := int64(1); id <= int64(len(deps)); id++ {
		r := planStepRow{PlanStep: PlanStep{ID: id, Title: "s" + strconv.FormatInt(id, 10)}}
		for _, d := range deps[id] {
			kind, ref, _ := cutKind(d)
			r.DependsOn = append(r.DependsOn, LinkEnd{Kind: kind, ID: ref})
		}
		rows = append(rows, r)
	}
	return rows
}

func cutKind(s string) (kind, id string, ok bool) {
	for i := range s {
		if s[i] == ':' {
			return s[:i], s[i+1:], true
		}
	}
	return "step", s, false
}

func waveIDs(p planShape) [][]int64 {
	var out [][]int64
	for _, w := range p.Waves {
		var ids []int64
		for _, n := range w {
			ids = append(ids, n.ID)
		}
		out = append(out, ids)
	}
	return out
}

func TestPlanShapeWavesAndChain(t *testing.T) {
	disp := func(r planStepRow) string { return r.Title }
	p := shapeOf(shapeSteps(map[int64][]string{1: nil, 2: {"1"}, 3: {"1"}, 4: {"2", "3"}, 5: {"1", "4"}, 6: {"5"}, 7: {"4", "6"}}), disp)
	if got := waveIDs(p); !reflect.DeepEqual(got, [][]int64{{1}, {2, 3}, {4}, {5}, {6}, {7}}) {
		t.Errorf("waves: %v", got)
	}
	if !reflect.DeepEqual(p.Chain, []int64{1, 2, 4, 5, 6, 7}) {
		t.Errorf("chain: %v", p.Chain)
	}
	if want := "7 steps in 6 waves · longest chain 1 → 2 → 4 → 5 → 6 → 7 · 2 run in parallel"; p.Summary() != want {
		t.Errorf("summary: %q", p.Summary())
	}

	p = shapeOf(shapeSteps(map[int64][]string{1: nil, 2: nil, 3: nil}), disp)
	if len(p.Waves) != 1 || p.Parallel != 3 || len(p.Chain) != 1 || p.Waves[0][0].Critical {
		t.Errorf("independent steps: %+v", p)
	}
	if want := "3 steps in 1 wave · 3 run in parallel"; p.Summary() != want {
		t.Errorf("summary: %q", p.Summary())
	}
}

func TestPlanShapeIgnoresNonStepsAndCycles(t *testing.T) {
	disp := func(r planStepRow) string { return r.Title }
	p := shapeOf(shapeSteps(map[int64][]string{1: {"todo:9", "task:abc"}, 2: {"1", "plan:3"}}), disp)
	if got := waveIDs(p); !reflect.DeepEqual(got, [][]int64{{1}, {2}}) {
		t.Errorf("a todo, task or plan is not a wave: %v", got)
	}
	p = shapeOf(shapeSteps(map[int64][]string{1: {"3"}, 2: {"1"}, 3: {"2"}, 4: {"4", "99"}}), disp)
	if p.Steps != 4 || len(p.Waves) == 0 || len(p.Chain) == 0 {
		t.Errorf("a cycle, a self-dependency and a missing step must still lay out: %+v", p)
	}
	if shapeOf(nil, disp).Summary() != "" {
		t.Errorf("no steps, no summary")
	}
}

func TestStepDisplay(t *testing.T) {
	if got := stepTitle(PlanStep{Title: "rent-api: add webhook", Repos: []string{"rent-api"}}); got != "add webhook" {
		t.Errorf("prefix kept: %q", got)
	}
	if got := stepTitle(PlanStep{Title: "rent-api: add webhook", Repos: []string{"other"}}); got != "rent-api: add webhook" {
		t.Errorf("prefix of a repo it does not touch is data: %q", got)
	}
	if got := usualAgentType([]PlanStep{{AgentType: "a"}, {AgentType: "b"}, {AgentType: "b"}}); got != "b" {
		t.Errorf("usual: %q", got)
	}
}
