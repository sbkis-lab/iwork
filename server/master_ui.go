package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

func (s *Server) masterRoutes(m *http.ServeMux) {
	m.HandleFunc("POST /p/{ref}/master/make", s.uiMakeMaster)
	m.HandleFunc("POST /p/{ref}/master/retire", s.uiRetireMaster)
	m.HandleFunc("POST /api/tasks/{ref}/master", s.apiTaskToMaster)
	m.HandleFunc("GET /api/tasks/{ref}/master", s.apiTaskMaster)
	m.HandleFunc("POST /t/{ref}/project", s.uiTaskToProject)
}

// uiMakeMaster makes one of a project's live sessions its master from the
// panel, and tells that session so: it started as a plain project session and
// was never given the master's brief.
func (s *Server) uiMakeMaster(w http.ResponseWriter, r *http.Request) {
	if actor(Scope{SessionID: strings.TrimSpace(r.Header.Get("X-Iwork-Session"))}) == "agent" {
		http.Error(w, "Only the operator chooses the master, from the panel.", http.StatusForbidden)
		return
	}
	ctx := r.Context()
	p, err := s.store.ResolveProject(ctx, r.PathValue("ref"))
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	id := strings.TrimSpace(r.FormValue("session"))
	retired, err := s.store.PromoteMaster(ctx, p.ID, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			refuse(w, r, http.StatusNotFound, "That session is not running in this project.", "/p/"+p.ID)
			return
		}
		s.uiStoreError(w, r, err)
		return
	}
	untold := s.tellMaster(ctx, p, id, fmt.Sprintf("The operator has made this session the master of project '%s'. It started as a plain project session, so what follows replaces what it was told then. Run 'iwork context' to see the project as it stands.", p.Name))
	msg := "This session is now the master."
	if len(retired) > 0 {
		msg += " The one before it keeps running as a plain project session."
	}
	if untold != "" {
		msg += " It could not be told so (" + untold + "): tell it to run 'iwork context'."
	}
	flash(w, r, msg)
	back(w, r, "/p/"+p.ID)
}

// tellMaster sends a session just made the master intro and the master's
// brief, and says why it could not, if it could not. The session is the
// master by then either way.
func (s *Server) tellMaster(ctx context.Context, p Project, id, intro string) (untold string) {
	brief, err := s.store.Render(ctx, "master-session", nil, &p)
	if err != nil {
		return "its brief could not be rendered: " + err.Error()
	}
	if _, err := s.sendMessage(ctx, id, intro+"\n\n"+brief, false); err != nil {
		var ref *refusal
		if errors.As(err, &ref) {
			return ref.Msg
		}
		return err.Error()
	}
	return ""
}

// uiRetireMaster takes the role from the project's master, which keeps
// running as a plain project session.
func (s *Server) uiRetireMaster(w http.ResponseWriter, r *http.Request) {
	if actor(Scope{SessionID: strings.TrimSpace(r.Header.Get("X-Iwork-Session"))}) == "agent" {
		http.Error(w, "Only the operator retires the master, from the panel.", http.StatusForbidden)
		return
	}
	p, err := s.store.ResolveProject(r.Context(), r.PathValue("ref"))
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	retired, err := s.store.RetireMaster(r.Context(), p.ID)
	if err != nil {
		s.uiStoreError(w, r, err)
		return
	}
	if len(retired) == 0 {
		refuse(w, r, http.StatusConflict, "This project has no live master.", "/p/"+p.ID)
		return
	}
	flash(w, r, "Retired: it keeps running as a plain project session.")
	back(w, r, "/p/"+p.ID)
}
