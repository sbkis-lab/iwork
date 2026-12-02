package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Claude Code's session transcripts are JSONL files it writes for itself; the
// format is undocumented and changes, so everything here reads defensively and
// anything not understood is skipped rather than shown or failed on.

const (
	transcriptTailBytes = 256 << 10
	transcriptMaxBytes  = 1 << 20
	transcriptItems     = 40
	transcriptEnough    = 12
)

type TranscriptItem struct {
	Kind string // user, assistant, tool, result, compact
	Text string
	At   string
	Err  bool
}

// readTranscriptTail parses only the end of the file: transcripts grow to
// many megabytes and tiles poll every few seconds. Claude Code also writes
// request copies that can be 100 KB a line, so when the last window holds too
// little conversation it looks further back, up to a cap.
func readTranscriptTail(path string, window, max int64, n int) ([]TranscriptItem, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	for {
		off := st.Size() - window
		if off < 0 {
			off = 0
		}
		buf := make([]byte, st.Size()-off)
		if _, err := f.ReadAt(buf, off); err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if off > 0 {
			// The first line is cut where the read began.
			if i := bytes.IndexByte(buf, '\n'); i >= 0 {
				buf = buf[i+1:]
			} else {
				buf = nil
			}
		}
		items := parseTranscript(buf, n)
		if len(items) >= transcriptEnough || off == 0 || window >= max {
			return items, nil
		}
		window *= 2
	}
}

type transcriptCached struct {
	size  int64
	mod   time.Time
	items []TranscriptItem
}

// Tiles poll whether or not the agent wrote anything, so an unchanged file is
// answered from memory.
var transcriptCache = struct {
	sync.Mutex
	m map[string]transcriptCached
}{m: map[string]transcriptCached{}}

func cachedTranscript(path string) ([]TranscriptItem, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	transcriptCache.Lock()
	c, ok := transcriptCache.m[path]
	transcriptCache.Unlock()
	if ok && c.size == st.Size() && c.mod.Equal(st.ModTime()) {
		return c.items, nil
	}
	items, err := readTranscriptTail(path, transcriptTailBytes, transcriptMaxBytes, transcriptItems)
	if err != nil {
		return nil, err
	}
	transcriptCache.Lock()
	if len(transcriptCache.m) >= 256 {
		transcriptCache.m = map[string]transcriptCached{}
	}
	transcriptCache.m[path] = transcriptCached{st.Size(), st.ModTime(), items}
	transcriptCache.Unlock()
	return items, nil
}

type transcriptLine struct {
	Type        string          `json:"type"`
	Timestamp   string          `json:"timestamp"`
	IsMeta      bool            `json:"isMeta"`
	IsSidechain bool            `json:"isSidechain"`
	IsSummary   bool            `json:"isCompactSummary"`
	Message     json.RawMessage `json:"message"`
}

type transcriptBlock struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input"`
	Content json.RawMessage `json:"content"`
	IsError bool            `json:"is_error"`
}

func parseTranscript(data []byte, n int) []TranscriptItem {
	var items []TranscriptItem
	for _, line := range bytes.Split(data, []byte("\n")) {
		var l transcriptLine
		if len(bytes.TrimSpace(line)) == 0 || json.Unmarshal(line, &l) != nil {
			continue
		}
		if (l.Type != "user" && l.Type != "assistant") || l.IsMeta || l.IsSidechain || len(l.Message) == 0 {
			continue
		}
		var m struct {
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(l.Message, &m) != nil {
			continue
		}
		var text string
		if json.Unmarshal(m.Content, &text) == nil {
			if it, ok := promptItem(l.Type, text, l.Timestamp, l.IsSummary); ok {
				items = append(items, it)
			}
			continue
		}
		var blocks []transcriptBlock
		if json.Unmarshal(m.Content, &blocks) != nil {
			continue
		}
		for _, b := range blocks {
			switch b.Type {
			case "text":
				if it, ok := promptItem(l.Type, b.Text, l.Timestamp, l.IsSummary); ok {
					items = append(items, it)
				}
			case "tool_use":
				items = append(items, TranscriptItem{Kind: "tool", Text: toolLine(b.Name, b.Input), At: l.Timestamp})
			case "tool_result":
				items = append(items, TranscriptItem{Kind: "result", Text: oneLine(blockText(b.Content), 160), At: l.Timestamp, Err: b.IsError})
			}
		}
	}
	if len(items) > n {
		items = items[len(items)-n:]
	}
	return items
}

var (
	reminderRe   = regexp.MustCompile(`(?s)<system-reminder>.*?</system-reminder>|<system-reminder>.*$`)
	compactStart = "This session is being continued from a previous conversation"
)

// promptItem drops what Claude Code injects as a user turn (command echoes,
// reminders) so the tile shows what a person or the agent actually said. The
// summary that opens a compacted session becomes one "compact" item.
func promptItem(kind, text, at string, summary bool) (TranscriptItem, bool) {
	if kind == "user" {
		text = reminderRe.ReplaceAllString(text, "")
	}
	text = strings.TrimSpace(text)
	switch {
	case text == "":
		return TranscriptItem{}, false
	case kind == "user" && (summary || strings.HasPrefix(text, compactStart)):
		return TranscriptItem{Kind: "compact", Text: text, At: at}, true
	case kind == "user" && (strings.HasPrefix(text, "<") || strings.HasPrefix(text, "Caveat:")):
		return TranscriptItem{}, false
	}
	return TranscriptItem{Kind: kind, Text: text, At: at}, true
}

func toolLine(name string, input json.RawMessage) string {
	var in map[string]any
	_ = json.Unmarshal(input, &in)
	for _, k := range []string{"command", "file_path", "path", "pattern", "url", "query", "description", "skill", "prompt", "code"} {
		if v, ok := in[k].(string); ok && strings.TrimSpace(v) != "" {
			return name + ": " + oneLine(v, 140)
		}
	}
	return name
}

// blockText is a tool result's text, which is either a string or a list of
// blocks.
func blockText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var bs []transcriptBlock
	if json.Unmarshal(raw, &bs) != nil {
		return ""
	}
	for _, b := range bs {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			return b.Text
		}
	}
	return ""
}

func oneLine(s string, max int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = strings.TrimSpace(s[:i]) + " …"
	}
	if r := []rune(s); len(r) > max {
		s = string(r[:max]) + "…"
	}
	return s
}

// insideDir resolves p and reports whether it lies under dir, so a transcript
// path recorded in the database cannot make the panel read any other file.
func insideDir(dir, p string) (string, bool) {
	if dir == "" || p == "" {
		return "", false
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", false
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(root, real)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return real, true
}

func (s *Store) sessionTranscript(ctx context.Context, id string) (string, error) {
	var path sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT transcript FROM sessions WHERE id = ?`, id).Scan(&path)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return path.String, err
}

// Transcript is what a session tile shows; nil when there is nothing that
// may be shown.
func (s *Server) Transcript(ctx context.Context, sessionID string) []TranscriptItem {
	p, err := s.store.sessionTranscript(ctx, sessionID)
	if err != nil {
		return nil
	}
	real, ok := insideDir(s.config.ClaudeDir, p)
	if !ok {
		return nil
	}
	items, err := cachedTranscript(real)
	if err != nil {
		return nil
	}
	return items
}
