package main

import (
	"net/http"
	"sort"
	"time"
)

// consultStat is one companion's consults in the page's range.
type consultStat struct {
	Type, Name string
	Count      int
	Failed     int
	Tasks      int
	AvgSeconds float64
	CostUSD    float64
}

func (s *Server) uiConsults(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	rng := q.Get("range")
	days := map[string]int{"24h": 1, "7d": 7, "30d": 30, "90d": 90}[rng]
	if days == 0 {
		rng, days = "30d", 30
	}
	f := ConsultFilter{AgentType: q.Get("type"), State: q.Get("state"), Since: time.Now().UTC().AddDate(0, 0, -days).Format(time.RFC3339), Limit: 1000}
	taskRef := q.Get("task")
	if taskRef != "" {
		t, err := s.store.ResolveTask(ctx, taskRef)
		if err != nil {
			s.render(w, r, "consults", pageData{"Title": "Consult log", "Range": rng, "TaskRef": taskRef, "Error": "No task '" + taskRef + "'."})
			return
		}
		f.TaskID = t.ID
	}
	cs, err := s.store.Consults(ctx, f)
	problem := ""
	if err != nil {
		problem = err.Error()
	}
	by := map[string]*consultStat{}
	tasks := map[string]map[string]bool{}
	var total float64
	for _, c := range cs {
		st := by[c.AgentType]
		if st == nil {
			st = &consultStat{Type: c.AgentType, Name: c.TypeName}
			by[c.AgentType], tasks[c.AgentType] = st, map[string]bool{}
		}
		st.Count++
		if c.State == "failed" {
			st.Failed++
		}
		asker := c.TaskID
		if c.PlanID > 0 {
			asker = c.PlanRef()
		}
		tasks[c.AgentType][asker] = true
		st.AvgSeconds += float64(c.DurationMS) / 1000
		st.CostUSD += c.CostUSD
		total += c.CostUSD
	}
	var stats []consultStat
	for k, st := range by {
		st.Tasks = len(tasks[k])
		st.AvgSeconds /= float64(st.Count)
		stats = append(stats, *st)
	}
	sort.Slice(stats, func(i, j int) bool { return stats[i].Count > stats[j].Count })
	types, _ := s.store.AgentTypes(ctx)
	shown := cs[:min(len(cs), 200)]
	s.render(w, r, "consults", pageData{"Title": "Consult log", "Consults": shown, "Total": len(cs), "Stats": stats, "Cost": total,
		"Types": types, "Range": rng, "Type": f.AgentType, "State": f.State, "TaskRef": taskRef, "Error": problem})
}
