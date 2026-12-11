package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// Claude Code's session transcripts are JSONL files it writes for itself; the
// format is undocumented and changes, so everything here reads defensively and
// anything not understood is skipped rather than shown or failed on.
//
// They also grow to many megabytes, with single lines of up to a megabyte or
// two (copies of whole requests) between the turns worth showing. So files are
// read from the end in chunks that only look for line boundaries; a line is
// read in full only when its first bytes say it can hold a conversation turn.

const (
	transcriptItems = 80
	scanChunk       = 512 << 10
	scanBudget      = 32 << 20
	maxLineBytes    = 8 << 20
	appendLimit     = 8 << 20
)

type TranscriptItem struct {
	Kind string // user, peer (another session's message), assistant, tool, result, compact, image (Text is its URL, or empty)
	Text string
	At   string
	Err  bool
	// From names the session a peer message came from.
	From string
}

// scanBack walks the lines of f that end at or before before, newest first,
// reading at most budget bytes. want sees a line's first bytes and its length
// and decides whether visit gets the line, which is only valid during the call.
// It returns the offset to continue from for older lines, 0 when the start of
// the file was reached.
func scanBack(f *os.File, before, budget int64, want func(prefix []byte, n int64) bool, visit func(start int64, line []byte) bool) (int64, error) {
	buf := make([]byte, scanChunk)
	var chunk []byte
	var lo int64
	lineEnd := before
	emit := func(start int64) (bool, error) {
		n := lineEnd - start
		if n <= 0 {
			return true, nil
		}
		hi := lo + int64(len(chunk))
		var prefix []byte
		if start >= lo && (hi-start >= 64 || lineEnd <= hi) {
			prefix = chunk[start-lo:]
			if len(prefix) > 64 {
				prefix = prefix[:64]
			}
		} else {
			prefix = make([]byte, min(n, 64))
			if _, err := f.ReadAt(prefix, start); err != nil {
				return false, err
			}
		}
		if !want(prefix, n) {
			return true, nil
		}
		var line []byte
		if start >= lo && lineEnd <= hi {
			line = chunk[start-lo : lineEnd-lo]
		} else {
			line = make([]byte, n)
			if _, err := f.ReadAt(line, start); err != nil {
				return false, err
			}
		}
		return visit(start, line), nil
	}
	for pos := before; pos > 0; {
		lo = max(pos-scanChunk, 0)
		chunk = buf[:pos-lo]
		if _, err := f.ReadAt(chunk, lo); err != nil {
			return 0, err
		}
		rest := chunk
		for {
			i := bytes.LastIndexByte(rest, '\n')
			if i < 0 {
				break
			}
			start := lo + int64(i) + 1
			more, err := emit(start)
			if err != nil {
				return 0, err
			}
			if !more {
				return start, nil
			}
			lineEnd = lo + int64(i)
			rest = rest[:i]
		}
		pos = lo
		if pos > 0 && before-pos >= budget {
			return lineEnd, nil
		}
	}
	_, err := emit(0)
	return 0, err
}

// eachLine is the forward counterpart of scanBack for bytes already in memory.
func eachLine(data []byte, want func(prefix []byte, n int64) bool, fn func(line []byte)) {
	for len(data) > 0 {
		line := data
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
		} else {
			data = nil
		}
		if len(line) == 0 {
			continue
		}
		p := line
		if len(p) > 64 {
			p = p[:64]
		}
		if want(p, int64(len(line))) {
			fn(line)
		}
	}
}

// lineType is the value of a leading "type" key; Claude Code's bookkeeping
// lines start with one, its conversation lines with a parent id.
func lineType(prefix []byte) (string, bool) {
	rest, ok := bytes.CutPrefix(prefix, []byte(`{"type":"`))
	if !ok {
		return "", false
	}
	i := bytes.IndexByte(rest, '"')
	if i < 0 {
		return "", false
	}
	return string(rest[:i]), true
}

func conversationLine(prefix []byte, n int64) bool {
	if n > maxLineBytes {
		return false
	}
	if t, ok := lineType(prefix); ok {
		return t == "user" || t == "assistant" || t == "attachment"
	}
	return true
}

func anyLine(_ []byte, n int64) bool { return n <= maxLineBytes }

// scanItems collects at least n items going back from before, whole lines at
// a time, oldest first, and says where to continue for earlier ones.
func scanItems(f *os.File, before int64, n int, want func([]byte, int64) bool, parse func([]byte) []TranscriptItem) ([]TranscriptItem, int64, error) {
	var groups [][]TranscriptItem
	count := 0
	reached, err := scanBack(f, before, scanBudget, want, func(_ int64, line []byte) bool {
		if it := parse(line); len(it) > 0 {
			groups = append(groups, it)
			count += len(it)
		}
		return count < n
	})
	if err != nil {
		return nil, 0, err
	}
	items := make([]TranscriptItem, 0, count)
	for i := len(groups) - 1; i >= 0; i-- {
		items = append(items, groups[i]...)
	}
	return items, reached, nil
}

// pageItems is one page of a file's conversation ending before the byte
// offset before (0 for the end of the file).
func pageItems(path string, before int64, n int, want func([]byte, int64) bool, parse func([]byte) []TranscriptItem) ([]TranscriptItem, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if before <= 0 || before > st.Size() {
		before = st.Size()
	}
	return scanItems(f, before, n, want, parse)
}

type tailEntry[S any] struct {
	mu     sync.Mutex
	fi     os.FileInfo
	parsed int64 // bytes of the file the state covers; -1 when it ended mid-line
	state  S
	ok     bool
}

// tailCache keeps what was derived from the end of each file. Transcripts only
// grow, so a file that is the same one as last time and longer is brought up
// to date from the appended bytes alone; anything else is read again from the
// end. Tiles poll whether or not the agent wrote anything.
type tailCache[S any] struct {
	mu sync.Mutex
	m  map[string]*tailEntry[S]
}

func (c *tailCache[S]) get(path string, rebuild func(f *os.File, size int64) (S, error), extend func(S, []byte) S) (S, error) {
	var zero S
	fi, err := os.Stat(path)
	if err != nil {
		return zero, err
	}
	c.mu.Lock()
	if c.m == nil || len(c.m) >= 256 {
		c.m = map[string]*tailEntry[S]{}
	}
	e := c.m[path]
	if e == nil {
		e = &tailEntry[S]{}
		c.m[path] = e
	}
	c.mu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	size := fi.Size()
	if e.ok && e.parsed >= 0 && size >= e.parsed && os.SameFile(e.fi, fi) {
		if size == e.parsed {
			return e.state, nil
		}
		if size-e.parsed <= appendLimit {
			f, err := os.Open(path)
			if err != nil {
				return zero, err
			}
			defer f.Close()
			data := make([]byte, size-e.parsed)
			if _, err := f.ReadAt(data, e.parsed); err != nil {
				return zero, err
			}
			cut := bytes.LastIndexByte(data, '\n')
			if cut < 0 {
				return e.state, nil
			}
			e.state = extend(e.state, data[:cut+1])
			e.parsed += int64(cut) + 1
			e.fi = fi
			return e.state, nil
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return zero, err
	}
	defer f.Close()
	state, err := rebuild(f, size)
	if err != nil {
		return zero, err
	}
	e.state, e.fi, e.ok, e.parsed = state, fi, true, size
	if size > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], size-1); err != nil || last[0] != '\n' {
			e.parsed = -1
		}
	}
	return state, nil
}

var itemsCache tailCache[[]TranscriptItem]

// tailItems is the newest transcriptItems items of the file.
func tailItems(path string, want func([]byte, int64) bool, parse func([]byte) []TranscriptItem) ([]TranscriptItem, error) {
	return itemsCache.get(path, func(f *os.File, size int64) ([]TranscriptItem, error) {
		items, _, err := scanItems(f, size, transcriptItems, want, parse)
		if len(items) > transcriptItems {
			items = items[len(items)-transcriptItems:]
		}
		return items, err
	}, func(items []TranscriptItem, added []byte) []TranscriptItem {
		out := append([]TranscriptItem(nil), items...)
		eachLine(added, want, func(line []byte) { out = append(out, parse(line)...) })
		if len(out) > transcriptItems {
			out = out[len(out)-transcriptItems:]
		}
		return out
	})
}

type transcriptLine struct {
	Type        string          `json:"type"`
	Timestamp   string          `json:"timestamp"`
	IsMeta      bool            `json:"isMeta"`
	IsSidechain bool            `json:"isSidechain"`
	IsSummary   bool            `json:"isCompactSummary"`
	Message     json.RawMessage `json:"message"`
	// Attachment is what Claude Code adds to a turn; a message typed while
	// the agent works arrives as one (queued_command), not as a user line.
	Attachment json.RawMessage `json:"attachment"`
	// Origin's kind is peer for a message another session sent, which Claude
	// Code marks as meta although an agent wrote it.
	Origin struct {
		Kind string `json:"kind"`
	} `json:"origin"`
}

type transcriptBlock struct {
	Type string `json:"type"`
	// Source is an image's, sent inline.
	Source struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
	} `json:"source"`
	Text    string          `json:"text"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input"`
	Content json.RawMessage `json:"content"`
	IsError bool            `json:"is_error"`
}

func parseTranscript(data []byte, n int) []TranscriptItem {
	var items []TranscriptItem
	for _, line := range bytes.Split(data, []byte("\n")) {
		items = append(items, parseTranscriptLine(line)...)
	}
	if len(items) > n {
		items = items[len(items)-n:]
	}
	return items
}

func parseTranscriptLine(line []byte) []TranscriptItem {
	var l transcriptLine
	if len(bytes.TrimSpace(line)) == 0 || json.Unmarshal(line, &l) != nil {
		return nil
	}
	if l.Type == "attachment" && !l.IsSidechain {
		return queuedItem(l)
	}
	if (l.Type != "user" && l.Type != "assistant") || (l.IsMeta && l.Origin.Kind != "peer") || l.IsSidechain || len(l.Message) == 0 {
		return nil
	}
	var m struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(l.Message, &m) != nil {
		return nil
	}
	var items []TranscriptItem
	var text string
	if json.Unmarshal(m.Content, &text) == nil {
		if it, ok := promptItem(l.Type, text, l.Timestamp, l.IsSummary); ok {
			items = append(items, it)
		}
		return items
	}
	var blocks []transcriptBlock
	if json.Unmarshal(m.Content, &blocks) != nil {
		return nil
	}
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if it, ok := promptItem(l.Type, b.Text, l.Timestamp, l.IsSummary); ok {
				items = append(items, it)
			}
		case "image":
			if l.Type == "user" {
				items = append(items, TranscriptItem{Kind: "image", Text: seenImage(b.Source.MediaType, b.Source.Data), At: l.Timestamp})
			}
		case "tool_use":
			items = append(items, TranscriptItem{Kind: "tool", Text: toolLine(b.Name, b.Input), At: l.Timestamp})
		case "tool_result":
			if text := withoutHarness(hookRefusal(blockText(b.Content))); text != "" {
				items = append(items, TranscriptItem{Kind: "result", Text: oneLine(text, 160), At: l.Timestamp, Err: b.IsError})
			}
		}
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
	case kind == "user" && strings.Contains(text, "<cross-session-message"):
		return peerItem(text, at)
	case kind == "user" && (strings.HasPrefix(text, "<") || strings.HasPrefix(text, "Caveat:")):
		return TranscriptItem{}, false
	}
	return TranscriptItem{Kind: kind, Text: text, At: at}, true
}

// queuedItem is a message that reached the agent mid-turn: the operator's,
// or another session's.
func queuedItem(l transcriptLine) []TranscriptItem {
	var a struct {
		Type   string `json:"type"`
		Prompt string `json:"prompt"`
	}
	if json.Unmarshal(l.Attachment, &a) != nil || a.Type != "queued_command" {
		return nil
	}
	if it, ok := promptItem("user", a.Prompt, l.Timestamp, false); ok {
		return []TranscriptItem{it}
	}
	return nil
}

var peerFromRe = regexp.MustCompile(`<cross-session-message[^>]*\bfrom-name="([^"]*)"[^>]*>`)

// peerItem is a message another agent session sent: who from, and what it
// said, without the envelope it came in.
func peerItem(text, at string) (TranscriptItem, bool) {
	loc := peerFromRe.FindStringSubmatchIndex(text)
	if loc == nil {
		return TranscriptItem{}, false
	}
	body := text[loc[1]:]
	for _, end := range []string{"</cross-session-message>", "<artifact-content"} {
		if i := strings.Index(body, end); i >= 0 {
			body = body[:i]
		}
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return TranscriptItem{}, false
	}
	return TranscriptItem{Kind: "peer", Text: body, From: text[loc[2]:loc[3]], At: at}, true
}

func toolLine(name string, input json.RawMessage) string {
	var in map[string]any
	_ = json.Unmarshal(input, &in)
	for _, k := range []string{"command", "cmd", "file_path", "path", "pattern", "url", "query", "description", "skill", "prompt", "code"} {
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

// Claude Code reports a hook's refusal as "PreToolUse:Read hook error: [<hook
// command>]: <reason>"; the reason is what a reader wants.
var hookErrorPrefix = regexp.MustCompile(`^\s*PreToolUse:\S+ hook error: \[[^\]]*\]:\s*`)

func hookRefusal(s string) string {
	if loc := hookErrorPrefix.FindStringIndex(s); loc != nil {
		return "Refused: " + s[loc[1]:]
	}
	return s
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

// sessionFile is the agent harness and the transcript path recorded for a
// session; the path is never taken from a request.
func (s *Store) sessionFile(ctx context.Context, id string) (agent, path string, err error) {
	var a, p sql.NullString
	err = s.db.QueryRowContext(ctx, `SELECT agent, transcript FROM sessions WHERE id = ?`, id).Scan(&a, &p)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	return a.String, p.String, err
}
