package main

import (
	"reflect"
	"testing"
)

func TestStoriesFollowRenumberedFindings(t *testing.T) {
	o := ReviewOverview{Stories: []Story{{Findings: []string{"F3", "F9"}, Before: "See F3.", Path: []PathStep{{Action: "as F3 says", Findings: []string{"F3"}}}}}}
	o.rewriteRefs(map[string]string{"F3": "F1", "F9": ""})
	x := o.Stories[0]
	if !reflect.DeepEqual(x.Findings, []string{"F1"}) || x.Before != "See F1." || x.Path[0].Action != "as F1 says" || x.Path[0].Findings[0] != "F1" {
		t.Errorf("%+v", x)
	}
}

func TestAStoryIsDrawnWithItsLabelsInRoom(t *testing.T) {
	long := "POST /api/blacklist/proposals with entity_id and officer"
	d := storyDiagram(Story{Actor: "Finance staff", Path: []PathStep{
		{From: "Finance staff", To: "finance-frontend: Blacklist page", Action: "opens it", Status: "same"},
		{From: "finance-frontend: Blacklist page", To: "rent-api: proposals", Action: long, Status: "breaks"},
		{From: "rent-api: proposals", To: "rent-api: proposals", Action: "checks the claim", Status: "new"},
		{From: "rent-api: proposals", To: "finance-frontend: Blacklist page", Action: "201", Status: "changed"},
	}}, 3)
	if len(d.Lanes) != 3 || !d.Lanes[0].Actor || d.Lanes[1].Repo != "finance-frontend" || d.Lanes[1].Name != "Blacklist page" {
		t.Fatalf("lanes: %+v", d.Lanes)
	}
	if room := d.Lanes[2].CX - d.Lanes[1].CX; room < 6*len([]rune(d.Steps[1].Label)) {
		t.Errorf("the label between two lanes has %dpx for %q", room, d.Steps[1].Label)
	}
	if d.Steps[2].Anchor != "start" || d.Steps[3].Path == "" || d.W < d.Steps[2].LX {
		t.Errorf("a step inside one participant loops back to it: %+v", d.Steps[2])
	}
	d = storyDiagram(Story{Actor: "Tenant", Path: []PathStep{
		{From: "Tenant", To: "api: leases", Action: "ends it", Status: "same"},
		{From: "api: leases", To: "api: leases", Action: "refund(lease) and write the ledger", Status: "new", Findings: []string{"F1", "F2"}},
		{From: "api: leases", To: "api: database", Action: "writes", Status: "new"},
	}}, 0)
	if lx, end := d.Steps[1].LX+int(6.6*float64(len([]rune(d.Steps[1].Label))+6)), d.Lanes[2].CX; lx > end {
		t.Errorf("a step inside one participant is drawn across the next lane: ends at %d, next lifeline at %d", lx, end)
	}
	if storyDiagram(Story{}, 0) != nil {
		t.Error("a story without a path has no diagram")
	}
}
