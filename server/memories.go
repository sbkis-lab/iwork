package main

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Claude Code keeps its auto-memory per working directory, in
// <claude-dir>/<slug>/memory, where the slug is the absolute path with every
// character outside [A-Za-z0-9] replaced by '-'. A master works in its
// project's workspace and a task agent in its task folder, so the database
// knows which directories on this machine are iwork's. Read-only: Claude Code
// reads them from disk, so the files stay the source of truth.

var nonAlnum = regexp.MustCompile(`[^A-Za-z0-9]`)

func claudeSlug(dir string) string { return nonAlnum.ReplaceAllString(dir, "-") }

type MemoryFile struct {
	Name    string
	Size    int64
	ModTime string
}

type MemorySet struct {
	Slug  string
	Label string
	Kind  string
	Link  string
	Files []MemoryFile
}

func (s *Server) memoryFiles(slug string) []MemoryFile {
	if s.config.ClaudeDir == "" || slug == "" || strings.ContainsAny(slug, "/\\") || slug[0] == '.' {
		return nil
	}
	entries, err := os.ReadDir(filepath.Join(s.config.ClaudeDir, slug, "memory"))
	if err != nil {
		return nil
	}
	var out []MemoryFile
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, MemoryFile{e.Name(), info.Size(), info.ModTime().UTC().Format("2006-01-02T15:04:05Z")})
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].Name == "MEMORY.md") != (out[j].Name == "MEMORY.md") {
			return out[i].Name == "MEMORY.md"
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// MemorySets: one per project workspace and task folder this machine holds.
// Other directories' memory (plain repos, home) is not iwork's to show.
func (s *Server) MemorySets(ctx context.Context) []MemorySet {
	if s.config.ClaudeDir == "" {
		return nil
	}
	var out []MemorySet
	rows, err := s.store.db.QueryContext(ctx, `SELECT 'project', p.name, p.id, w.path FROM project_workspaces w JOIN projects p ON p.id = w.project_id WHERE w.server_id = ?
		UNION ALL SELECT 'task', t.name, t.id, l.path FROM task_locations l JOIN tasks t ON t.id = l.task_id WHERE l.server_id = ?`, s.store.Self, s.store.Self)
	if err != nil {
		return nil
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var kind, name, id, dir string
		if rows.Scan(&kind, &name, &id, &dir) != nil {
			continue
		}
		slug := claudeSlug(dir)
		if seen[slug] {
			continue
		}
		seen[slug] = true
		files := s.memoryFiles(slug)
		if len(files) == 0 {
			continue
		}
		link := "/p/" + id
		if kind == "task" {
			link = "/t/" + id
		}
		out = append(out, MemorySet{Slug: slug, Label: name, Kind: kind, Link: link, Files: files})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind == "project"
		}
		return out[i].Label < out[j].Label
	})
	return out
}

func (s *Server) readMemory(ctx context.Context, slug, name string) ([]byte, bool) {
	if name == "" || strings.ContainsAny(name, "/\\") || name[0] == '.' || !strings.HasSuffix(name, ".md") {
		return nil, false
	}
	owned := false
	for _, set := range s.MemorySets(ctx) {
		if set.Slug == slug {
			owned = true
		}
	}
	if !owned {
		return nil, false
	}
	b, err := os.ReadFile(filepath.Join(s.config.ClaudeDir, slug, "memory", name))
	return b, err == nil
}
