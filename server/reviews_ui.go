package main

import (
	"cmp"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func (s *Server) reviewRoutes(m *http.ServeMux) {
	m.HandleFunc("GET /reviews", s.uiReviews)
	m.HandleFunc("POST /reviews/{id}/{action}", s.uiReviewAction)
}

func (s *Server) uiReviews(w http.ResponseWriter, r *http.Request) {
	rs, err := s.store.PRReviews(r.Context(), PRReviewFilter{Limit: 100})
	if err != nil {
		fail(w, err, "reviews")
		return
	}
	watched, _ := s.store.watchedPRs(r.Context())
	set := s.store.ReviewSettings(r.Context())
	s.render(w, r, "reviews", pageData{"Title": "PR reviews", "Reviews": rs, "Watched": len(watched), "Set": set,
		"Sync": s.store.PRSyncStatus(), "Type": s.triageType(r.Context(), set.AgentType), "Live": true, "Poll": "15s"})
}

// uiReviewAction moves a review on by hand: triage now what is still
// collecting, triage again what failed, or hand on what is held.
func (s *Server) uiReviewAction(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if actor(Scope{SessionID: strings.TrimSpace(r.Header.Get("X-Iwork-Session"))}) == "agent" {
		http.Error(w, "Only the operator moves a PR review on, from the panel.", http.StatusForbidden)
		return
	}
	ctx := r.Context()
	past := s.store.now().Add(-reviewQuiet).UTC().Format(time.RFC3339)
	switch r.PathValue("action") {
	case "triage":
		moved, err := s.store.reviewMove(ctx, id, []string{"collecting", "failed", "dropped"}, "collecting", map[string]any{"last_comment": past, "note": "", "attempts": 0})
		if err != nil {
			s.uiStoreError(w, r, err)
			return
		}
		if !moved {
			refuse(w, r, http.StatusConflict, "It is already past triage.", "/reviews")
			return
		}
		s.startTriage(ctx, id)
		flash(w, r, "Triaging it now.")
	case "deliver":
		if err := s.deliverReview(ctx, id); err != nil {
			s.uiStoreError(w, r, err)
			return
		}
		rv, err := s.store.PRReview(ctx, id)
		if err != nil {
			s.uiStoreError(w, r, err)
			return
		}
		if rv.State != "delivered" {
			refuse(w, r, http.StatusConflict, "Not handed on: "+cmp.Or(rv.Note, "it is "+rv.State), "/reviews")
			return
		}
		flash(w, r, "Handed to the task's agent.")
	case "drop":
		moved, err := s.store.reviewMove(ctx, id, []string{"collecting", "held", "failed", "ready"}, "dropped", map[string]any{"note": "dropped from the panel"})
		if err != nil {
			s.uiStoreError(w, r, err)
			return
		}
		if !moved {
			refuse(w, r, http.StatusConflict, "It is being triaged or handed on; drop it once that is done.", "/reviews")
			return
		}
		flash(w, r, "Dropped.")
	default:
		http.NotFound(w, r)
		return
	}
	back(w, r, "/reviews")
}

type reviewStep struct {
	Name, Class, Tip string
}

// Steps are the review's way through the pipeline: done, current or to come,
// with the current one marked when it went wrong or waits.
func (r PRReview) Steps() []reviewStep {
	names := []string{"collecting", "triaging", "ready", "delivered"}
	at := map[string]int{"collecting": 0, "triaging": 1, "failed": 1, "ready": 2, "held": 2, "delivering": 3, "delivered": 3, "dropped": -1}[r.State]
	out := make([]reviewStep, len(names))
	for i, n := range names {
		c := "todo"
		switch {
		case at < 0:
			c = "off"
		case i < at:
			c = "done"
		case i == at:
			c = "on"
		}
		out[i] = reviewStep{Name: n, Class: c}
	}
	switch r.State {
	case "failed":
		out[1] = reviewStep{Name: "failed", Class: "bad", Tip: r.Note}
	case "held":
		out[2] = reviewStep{Name: "held", Class: "wait", Tip: r.Note}
	case "delivered":
		if r.MessageState == msgQueued {
			out[3] = reviewStep{Name: "queued", Class: "on", Tip: "Typed in when the agent's current turn ends"}
		} else {
			out[3].Class = "done"
		}
	}
	return out
}

// Since is when the review entered its current step.
func (r PRReview) Since() string {
	switch r.State {
	case "collecting":
		return r.LastComment
	case "triaging":
		return r.StartedAt
	case "delivered":
		return cmp.Or(r.DeliveredAt, r.UpdatedAt)
	}
	return r.UpdatedAt
}

func (r PRReview) Seconds() string {
	if r.DurationMS == 0 {
		return ""
	}
	return (time.Duration(r.DurationMS) * time.Millisecond).Round(time.Second).String()
}

func (r PRReview) Authors() []string { return reviewAuthors(r.Comments) }

func (c PRComment) Head() string { return commentHead(c) }
