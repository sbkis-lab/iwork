package main

import (
	"fmt"
	"net/http"
	"strings"
)

// sessionAttention is 'iwork ask' and 'iwork waiting': an agent says what its
// turn ended on. kind=ask opens a question (question, recommend), kind=waiting
// takes what and an optional pr (with pr_hint, the owner/repo the CLI found).
func (s *Server) sessionAttention(w http.ResponseWriter, r *http.Request) {
	sc, _, _, ok := s.requireScope(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	x, err := s.store.CallerSession(ctx, sc)
	if err != nil {
		fail(w, err, "session")
		return
	}
	if x.Role == "assistant" {
		writeText(w, http.StatusForbidden, "the assistant has no turn to say anything about")
		return
	}
	switch r.FormValue("kind") {
	case "ask":
		q, created, err := s.store.AddQuestion(ctx, x.ID, r.FormValue("question"), r.FormValue("recommend"), "agent", "")
		if err != nil {
			fail(w, err, "question")
			return
		}
		verb := "Recorded"
		if !created {
			verb = "Already open"
		}
		writeText(w, http.StatusOK, fmt.Sprintf("%s %s: this session is asking you. It stays open until the operator answers it; when they do, run: iwork answered %s", verb, q.Ref(), q.Ref()))
	case "waiting":
		var pr *PRRef
		if ref := strings.TrimSpace(r.FormValue("pr")); ref != "" {
			p, err := s.store.ResolvePRRef(ctx, ref, r.FormValue("pr_hint"))
			if err != nil {
				fail(w, err, "pull request")
				return
			}
			pr = &p
		}
		kept, err := s.store.WaitOnSomething(ctx, x.ID, r.FormValue("what"), pr)
		if err != nil {
			fail(w, err, "wait")
			return
		}
		if !kept {
			writeText(w, http.StatusOK, "Not recorded: this turn already asks the operator something, and that stands.")
			return
		}
		msg := "Recorded: this session is waiting on something else, not on you."
		if pr != nil {
			msg += " It ends when " + pr.String() + " merges, its checks finish or it is reviewed."
		}
		writeText(w, http.StatusOK, msg)
	default:
		writeText(w, http.StatusBadRequest, "kind is ask or waiting")
	}
}

// answerQuestion is 'iwork answered': an agent closes one of its own questions
// when the operator has answered it. A question is its own task's, or for a
// master its project's own, never another agent's.
func (s *Server) answerQuestion(w http.ResponseWriter, r *http.Request) {
	sc, _, _, ok := s.requireScope(w, r)
	if !ok {
		return
	}
	id, ok := parseQuestionRef(r.PathValue("id"))
	if !ok {
		writeText(w, http.StatusBadRequest, "a question id looks like q12")
		return
	}
	q, err := s.store.Question(r.Context(), id)
	if err != nil {
		fail(w, err, "question "+r.PathValue("id"))
		return
	}
	if (sc.TaskID != "" && q.TaskID != sc.TaskID) || (sc.TaskID == "" && (q.TaskID != "" || q.ProjectID != sc.ProjectID)) {
		writeText(w, http.StatusForbidden, q.Ref()+" is not this session's question")
		return
	}
	n, err := s.store.CloseQuestions(r.Context(), QuestionFilter{}, []int64{id}, questionAnswered, byAgent, r.FormValue("note"))
	if err != nil {
		fail(w, err, "question")
		return
	}
	if n == 0 {
		writeText(w, http.StatusOK, q.Ref()+" is already closed ("+q.ResolvedLabel()+").")
		return
	}
	writeText(w, http.StatusOK, "Marked "+q.Ref()+" answered.")
}
