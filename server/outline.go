package main

import (
	"slices"
	"strconv"
	"strings"
)

// outlineView is what the overview components (outline.html) draw: a code
// review's overview with the code behind each row, or a plan's design, which
// has no code yet.
type outlineView struct {
	Planned   bool
	Claims    []claimView
	Diagram   *diagram
	Tables    []tableView
	Flows     []flowView
	Behaviour []behaviourView
	Others    []otherView
}

type claimView struct {
	Claim
	View *codeView
}

type behaviourView struct {
	BehaviourChange
	View *codeView
}

type otherView struct {
	RepoEffect
	View *codeView
}

type tableView struct {
	TableChange
	View *codeView
	Note string
}

type flowView struct {
	Name  string
	Also  bool
	Steps []FlowStep
	// Anchor and Designs are a plan's: the id a link to the flow goes to, and
	// the designs that show it.
	Anchor  string
	Designs []designRef
}

// planOutline is a plan's design for those components. An entity that only
// exists to compare with is drawn in the diagram, without a table of its own.
func planOutline(d PlanDesign) outlineView {
	o := d.Overview()
	v := outlineView{Planned: true, Diagram: tableDiagram(o)}
	for _, x := range o.Claims {
		v.Claims = append(v.Claims, claimView{Claim: x})
	}
	for i, t := range o.Tables {
		if t.Status != "existing" {
			v.Tables = append(v.Tables, tableView{TableChange: t, Note: d.Model[i].Note})
		}
	}
	for _, f := range d.Flows {
		fv := flowView{Name: f.Name, Anchor: "flow-" + strconv.FormatInt(f.ID, 10)}
		for _, a := range d.Artifacts {
			if slices.ContainsFunc(a.Flows, func(n string) bool { return strings.EqualFold(n, f.Name) }) {
				fv.Designs = append(fv.Designs, designRef{a.Title, a.URL})
			}
		}
		for _, st := range f.Steps {
			fv.Steps = append(fv.Steps, st.FlowStep())
		}
		v.Flows = append(v.Flows, fv)
	}
	for _, x := range o.Behaviour {
		v.Behaviour = append(v.Behaviour, behaviourView{BehaviourChange: x})
	}
	for _, x := range o.Others {
		v.Others = append(v.Others, otherView{RepoEffect: x})
	}
	return v
}
