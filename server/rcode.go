package main

import (
	"context"
	"fmt"
	"html/template"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"
)

// maxHighlight is the size past which a file is shown without colours.
const maxHighlight = 400 << 10

// codeSeg is a run of one line in one colour; Mark is the part of a changed
// line that differs from the line it replaces.
type codeSeg struct {
	Class, Text string
	Mark        bool
}

// sourceFile is a file at a commit, highlighted whole and then cut into lines,
// so a string or comment that spans lines is coloured right in any excerpt.
type sourceFile struct {
	Lines []string
	segs  [][]codeSeg
	// quiet lines hold nothing but comment or docstring.
	quiet []bool
}

func tokenClass(t chroma.TokenType) string {
	switch {
	case t.InCategory(chroma.Comment):
		return "c"
	case t == chroma.KeywordConstant || t.InSubCategory(chroma.LiteralNumber):
		return "n"
	case t.InCategory(chroma.Keyword) || t == chroma.OperatorWord:
		return "k"
	case t.InSubCategory(chroma.LiteralString):
		return "s"
	case t == chroma.NameFunction || t == chroma.NameClass || t == chroma.NameTag:
		return "f"
	case t == chroma.NameDecorator || t == chroma.NameAttribute || t == chroma.NameBuiltin:
		return "b"
	}
	return ""
}

func newSourceFile(path string, body []byte) *sourceFile {
	f := &sourceFile{Lines: fileLines(body)}
	f.quiet = make([]bool, len(f.Lines))
	f.segs = make([][]codeSeg, len(f.Lines))
	for i, l := range f.Lines {
		f.segs[i] = []codeSeg{{Text: l}}
	}
	text := string(body)
	lexer := lexers.Match(path)
	if lexer == nil && strings.HasPrefix(text, "#!") {
		// A script with no extension says what it is on its first line.
		for name, lang := range map[string]string{"bash": "bash", "/sh": "bash", "zsh": "bash", "python": "python", "node": "javascript", "ruby": "ruby"} {
			if strings.Contains(f.Lines[0], name) {
				lexer = lexers.Get(lang)
			}
		}
	}
	if lexer == nil || len(body) > maxHighlight || !utf8.ValidString(text) {
		return f
	}
	it, err := chroma.Coalesce(lexer).Tokenise(&chroma.TokeniseOptions{State: "root"}, text)
	if err != nil {
		return f
	}
	segs := [][]codeSeg{nil}
	quiet, loud := []bool{false}, []bool{false}
	for tok := it(); tok != chroma.EOF; tok = it() {
		class := tokenClass(tok.Type)
		comment := class == "c" || tok.Type == chroma.LiteralStringDoc
		for i, part := range strings.Split(tok.Value, "\n") {
			if i > 0 {
				segs, quiet, loud = append(segs, nil), append(quiet, false), append(loud, false)
			}
			if part == "" {
				continue
			}
			n := len(segs) - 1
			segs[n] = append(segs[n], codeSeg{Class: class, Text: part})
			if strings.TrimSpace(part) != "" {
				if comment {
					quiet[n] = true
				} else {
					loud[n] = true
				}
			}
		}
	}
	// A lexer that drops or changes a character would show code that is not
	// there: such a file keeps its plain lines.
	for i, l := range f.Lines {
		if i >= len(segs) || joinSegs(segs[i]) != l {
			return f
		}
	}
	for i := range f.Lines {
		f.segs[i], f.quiet[i] = segs[i], quiet[i] && !loud[i]
	}
	return f
}

func joinSegs(segs []codeSeg) string {
	var b strings.Builder
	for _, s := range segs {
		b.WriteString(s.Text)
	}
	return b.String()
}

// markSegs marks the bytes from a to b of a line.
func markSegs(segs []codeSeg, a, b int) []codeSeg {
	if a >= b {
		return segs
	}
	var out []codeSeg
	at := 0
	for _, s := range segs {
		x, y := min(max(a-at, 0), len(s.Text)), min(max(b-at, 0), len(s.Text))
		for _, p := range []codeSeg{{s.Class, s.Text[:x], false}, {s.Class, s.Text[x:y], true}, {s.Class, s.Text[y:], false}} {
			if p.Text != "" {
				out = append(out, p)
			}
		}
		at += len(s.Text)
	}
	return out
}

// changedSpan is where two versions of a line differ: from the end of what they
// share at the front to the start of what they share at the back. ok is false
// when they share too little for the rest to say anything.
func changedSpan(a, b string) (start, endA, endB int, ok bool) {
	for start < len(a) && start < len(b) {
		ra, n := utf8.DecodeRuneInString(a[start:])
		rb, _ := utf8.DecodeRuneInString(b[start:])
		if ra != rb || a[start:start+n] != b[start:min(start+n, len(b))] {
			break
		}
		start += n
	}
	endA, endB = len(a), len(b)
	for endA > start && endB > start {
		ra, n := utf8.DecodeLastRuneInString(a[start:endA])
		rb, m := utf8.DecodeLastRuneInString(b[start:endB])
		if ra != rb || n != m || a[endA-n:endA] != b[endB-m:endB] {
			break
		}
		endA, endB = endA-n, endB-m
	}
	shared := len(strings.TrimSpace(a[:start])) + len(strings.TrimSpace(a[endA:]))
	return start, endA, endB, shared*3 >= max(len(strings.TrimSpace(a)), len(strings.TrimSpace(b)))
}

// CodeLine is a line as the page draws it.
type CodeLine struct {
	Old, New int
	// Kind is add, del or empty for a line that did not change.
	Kind string
	// Key lines are the ones the evidence is about.
	Key  bool
	HTML template.HTML
}

func (l CodeLine) Sign() string { return map[string]string{"add": "+", "del": "−"}[l.Kind] }

// Num is the line's number on its own side.
func (l CodeLine) Num() int {
	if l.New == 0 {
		return l.Old
	}
	return l.New
}

func segHTML(segs []codeSeg) template.HTML {
	var b strings.Builder
	for _, s := range segs {
		// A carriage return alone would be drawn as a line of its own.
		text := template.HTMLEscapeString(strings.ReplaceAll(s.Text, "\r", ""))
		if s.Mark {
			b.WriteString("<mark>")
		}
		if s.Class != "" {
			b.WriteString(`<i class="z` + s.Class + `">` + text + "</i>")
		} else {
			b.WriteString(text)
		}
		if s.Mark {
			b.WriteString("</mark>")
		}
	}
	return template.HTML(b.String())
}

// reviewTree is one pull request's code: its diff, and the files on each side.
type reviewTree struct {
	Dir, Base, Head string
	Files           []*FileDiff
	byNew, byOld    map[string]*FileDiff

	mu      sync.Mutex
	read    map[string]*fileSlot
	raw     map[string][]byte
	classAt map[string]map[string][]classAt

	sizeOnce sync.Once
	size     reviewSize
	sized    atomic.Bool
}

func loadTree(ctx context.Context, dir, base, head string) (*reviewTree, error) {
	files, err := gitDiff(ctx, dir, base, head)
	if err != nil {
		return nil, err
	}
	t := &reviewTree{Dir: dir, Base: base, Head: head, Files: files, byNew: map[string]*FileDiff{}, byOld: map[string]*FileDiff{}, read: map[string]*fileSlot{}}
	for _, f := range files {
		if f.New != "" {
			t.byNew[f.New] = f
		}
		if f.Old != "" {
			t.byOld[f.Old] = f
		}
	}
	return t, nil
}

func (t *reviewTree) file(ctx context.Context, path string, old bool) (*sourceFile, error) {
	return t.open(ctx, path, old, true)
}

// open reads one side of a file. Sizing opens every changed file and keeps
// none: holding them all costs far more memory than reading again the few a
// page shows.
func (t *reviewTree) open(ctx context.Context, path string, old, keep bool) (*sourceFile, error) {
	commit := t.Head
	if old {
		commit = t.Base
	}
	key := commit + ":" + path
	t.mu.Lock()
	slot := t.read[key]
	if slot == nil && !keep {
		body, fetched := t.raw[key]
		delete(t.raw, key)
		t.mu.Unlock()
		if !fetched {
			var err error
			if body, err = gitBlob(ctx, t.Dir, commit, path); err != nil {
				return nil, err
			}
		}
		return newSourceFile(path, body), nil
	}
	if slot == nil {
		slot = &fileSlot{}
		t.read[key] = slot
	}
	t.mu.Unlock()
	// Pages drawn at the same time open the same files; each is read and
	// highlighted once.
	slot.once.Do(func() {
		t.mu.Lock()
		body, fetched := t.raw[key]
		delete(t.raw, key)
		t.mu.Unlock()
		if !fetched {
			body, slot.err = gitBlob(context.WithoutCancel(ctx), t.Dir, commit, path)
		}
		if slot.err == nil {
			slot.f = newSourceFile(path, body)
		}
	})
	if slot.err != nil {
		t.mu.Lock()
		if t.read[key] == slot {
			delete(t.read, key)
		}
		t.mu.Unlock()
	}
	return slot.f, slot.err
}

type fileSlot struct {
	once sync.Once
	f    *sourceFile
	err  error
}

// prefetch reads the files sizing opens, in a few git processes rather than
// one per file: both sides of each that is not told apart by its path.
func (t *reviewTree) prefetch(ctx context.Context) {
	keys := map[string][]string{}
	add := func(commit, path, oid string) {
		if path != "" && strings.Trim(oid, "0") != "" {
			keys[oid] = append(keys[oid], commit+":"+path)
		}
	}
	for _, f := range t.Files {
		p := f.Path()
		if f.Opaque || len(f.Hunks) == 0 || generatedPathRe.MatchString(p) || testPathRe.MatchString(p) || docsPathRe.MatchString(p) {
			continue
		}
		add(t.Base, f.Old, f.OldOID)
		add(t.Head, f.New, f.NewOID)
	}
	if len(keys) == 0 {
		return
	}
	// A batch git fails is read file by file when opened. Batches keep one
	// answer from holding a whole large change in memory at once.
	oids := slices.Collect(maps.Keys(keys))
	for batch := range slices.Chunk(oids, 256) {
		got, _ := gitBlobs(ctx, t.Dir, batch)
		t.mu.Lock()
		if t.raw == nil {
			t.raw = map[string][]byte{}
		}
		for oid, b := range got {
			for _, k := range keys[oid] {
				if t.read[k] == nil {
					t.raw[k] = b
				}
			}
		}
		t.mu.Unlock()
	}
}

// hunkLines draws a hunk, marking what changed inside a line where a run of
// removed lines is replaced by as many new ones.
func hunkLines(h DiffHunk, old, new *sourceFile) []CodeLine {
	segs := make([][]codeSeg, len(h.Lines))
	for i, l := range h.Lines {
		src, n := new, l.New
		if l.Kind == '-' {
			src, n = old, l.Old
		}
		segs[i] = []codeSeg{{Text: l.Text}}
		if src != nil && n >= 1 && n <= len(src.segs) && src.Lines[n-1] == l.Text {
			segs[i] = src.segs[n-1]
		}
	}
	for i := 0; i < len(h.Lines); {
		d := i
		for d < len(h.Lines) && h.Lines[d].Kind == '-' {
			d++
		}
		a := d
		for a < len(h.Lines) && h.Lines[a].Kind == '+' {
			a++
		}
		if n := d - i; n > 0 && a-d == n {
			for k := 0; k < n; k++ {
				if s, ea, eb, ok := changedSpan(h.Lines[i+k].Text, h.Lines[d+k].Text); ok {
					segs[i+k], segs[d+k] = markSegs(segs[i+k], s, ea), markSegs(segs[d+k], s, eb)
				}
			}
		}
		i = max(a, i+1)
	}
	out := make([]CodeLine, len(h.Lines))
	for i, l := range h.Lines {
		out[i] = CodeLine{Old: l.Old, New: l.New, Kind: map[byte]string{'+': "add", '-': "del"}[l.Kind], HTML: segHTML(segs[i])}
	}
	return out
}

// sides reads the two versions of a changed file; one that does not exist on a
// side is nil.
func (t *reviewTree) sides(ctx context.Context, f *FileDiff) (old, new *sourceFile, err error) {
	return t.sidesOf(ctx, f, true)
}

func (t *reviewTree) sidesOf(ctx context.Context, f *FileDiff, keep bool) (old, new *sourceFile, err error) {
	if f.Old != "" {
		if old, err = t.open(ctx, f.Old, true, keep); err != nil {
			return nil, nil, err
		}
	}
	if f.New != "" {
		new, err = t.open(ctx, f.New, false, keep)
	}
	return old, new, err
}

// excerpt is lines start to end of a file as a reader needs them: with what was
// removed between them when the file changed. With old, the lines are counted
// in the file as it was, and what was added is left out.
func (t *reviewTree) excerpt(ctx context.Context, path string, old bool, start, end int, key map[int]bool) ([]CodeLine, error) {
	src, err := t.file(ctx, path, old)
	if err != nil {
		return nil, err
	}
	if start < 1 || end < start || start > len(src.Lines) {
		return nil, fmt.Errorf("%s has %d lines, not %d to %d", path, len(src.Lines), start, end)
	}
	end = min(end, len(src.Lines))
	f := t.byNew[path]
	if old {
		f = t.byOld[path]
	}
	var hunks [][]CodeLine
	if f != nil {
		o, n, err := t.sides(ctx, f)
		if err != nil {
			return nil, err
		}
		for _, h := range f.Hunks {
			hunks = append(hunks, hunkLines(h, o, n))
		}
	}
	changed := map[int]CodeLine{}
	// before holds the removed lines shown above a line of the new file.
	before := map[int][]CodeLine{}
	for i, ls := range hunks {
		next := f.Hunks[i].NewStart
		if f.Hunks[i].NewLines == 0 {
			next++
		}
		for _, l := range ls {
			switch {
			case old && l.Kind != "add":
				l.New = 0
				changed[l.Old] = l
			case !old && l.Kind == "del":
				before[next] = append(before[next], l)
			case !old:
				changed[l.New] = l
				next = l.New + 1
			}
		}
	}
	var out []CodeLine
	for n := start; n <= end; n++ {
		// What was removed above the first line belongs to the code before it,
		// unless the line replaces it.
		if n > start || changed[n].Kind == "add" {
			out = append(out, before[n]...)
		}
		l, ok := changed[n]
		if !ok {
			l = CodeLine{New: n, HTML: segHTML(src.segs[n-1])}
			if old {
				l.Old, l.New = n, 0
			}
		}
		l.Key = key[n]
		out = append(out, l)
	}
	if after := before[end+1]; !old && len(after) > 0 && changed[end+1].Kind != "add" {
		out = append(out, after...)
	}
	return out, nil
}

// Kinds of changed file. Only code is put in front of the reader; the rest is
// counted and folded.
const (
	kindCode      = "code"
	kindTest      = "tests"
	kindDocs      = "docs"
	kindGenerated = "generated"
	kindComments  = "comments"
	kindMoved     = "moved"
)

var (
	generatedPathRe = regexp.MustCompile(`(?i)(^|/)(package-lock\.json|yarn\.lock|pnpm-lock\.yaml|bun\.lockb?|poetry\.lock|uv\.lock|pipfile\.lock|cargo\.lock|go\.sum|composer\.lock|gemfile\.lock)$|(^|/)(node_modules|__snapshots__|__generated__)/|^(vendor|dist)/|\.min\.(js|css)$|\.snap$|\.pb\.go$|_pb2(_grpc)?\.pyi?$|\.generated\.[a-z]+$|\.(js|css)\.map$`)
	testPathRe      = regexp.MustCompile(`(?i)(^|/)(tests?|__tests__|__mocks__|specs?|e2e|cypress|testdata|fixtures)/|(^|/)(test_[^/]*|conftest)\.py$|[._-](test|tests|spec|stories)\.[a-z]+$`)
	docsPathRe      = regexp.MustCompile(`(?i)\.(md|mdx|rst|adoc)$|(^|/)docs?/.*\.txt$|(^|/)(readme|license|changelog|notice|codeowners)(\.txt)?$`)
	generatedHeadRe = regexp.MustCompile(`(?i)code generated .*do not edit|@generated|autogenerated|auto-generated`)
	schemaPathRe    = regexp.MustCompile(`(?i)(^|/)(migrations?|alembic/versions|db/migrate)/[^/]+\.(py|sql|rb|ts|js|go)$`)
)

func (t *reviewTree) fileKind(ctx context.Context, f *FileDiff) string {
	p := f.Path()
	switch {
	case len(f.Hunks) == 0 && !f.Opaque && (f.Status == "R" || f.Status == "C"):
		return kindMoved
	case generatedPathRe.MatchString(p) || f.Opaque:
		return kindGenerated
	case testPathRe.MatchString(p):
		return kindTest
	case docsPathRe.MatchString(p):
		return kindDocs
	// Django writes "Generated by" at the top of a migration, which is the
	// part of a change most worth reading.
	case schemaPathRe.MatchString(p):
		return kindCode
	}
	if src, err := t.open(ctx, p, f.New == "", false); err == nil && generatedHeadRe.MatchString(strings.Join(src.Lines[:min(4, len(src.Lines))], "\n")) {
		return kindGenerated
	}
	return kindCode
}

// quietHunk is a hunk that changes only comments, docstrings or blank space.
func quietHunk(h DiffHunk, old, new *sourceFile) bool {
	quiet := true
	for _, l := range h.Lines {
		src, n := new, l.New
		switch l.Kind {
		case '-':
			src, n = old, l.Old
		case '+':
		default:
			continue
		}
		if strings.TrimSpace(l.Text) != "" && (src == nil || n > len(src.quiet) || !src.quiet[n-1]) {
			quiet = false
		}
	}
	// Indentation is meaning in Python and YAML, so only comments and blank
	// lines are quiet; a re-indented block is read.
	return quiet
}

// SchemaOp is a change to a table that a migration makes, read from its text.
type SchemaOp struct {
	Op, Table, Column, Path string
	Line                    int
}

func (o SchemaOp) String() string {
	s := o.Op + " " + o.Table
	if o.Column != "" {
		s += "." + o.Column
	}
	return fmt.Sprintf("%s (%s:%d)", s, o.Path, o.Line)
}

var (
	djangoOpRe  = regexp.MustCompile(`migrations\.(AddField|RemoveField|AlterField|RenameField|CreateModel|DeleteModel|RenameModel)\s*\(([^()]*)`)
	djangoArgRe = regexp.MustCompile(`(?:(\w+)\s*=\s*)?["']([\w.]+)["']`)
	sqlTableRe  = regexp.MustCompile("(?i)\\b(create|drop|alter)\\s+table\\s+(?:if\\s+(?:not\\s+)?exists\\s+)?(?:only\\s+)?[\"`]?([\\w.]+)[\"`]?")
	sqlColumnRe = regexp.MustCompile("(?i)\\b(add|drop|alter|rename)\\s+column\\s+(?:if\\s+(?:not\\s+)?exists\\s+)?[\"`]?(\\w+)[\"`]?")
	alembicRe   = regexp.MustCompile(`op\.(add_column|drop_column|alter_column|create_table|drop_table)\s*\(\s*["']([\w.]+)["'](?:\s*,\s*(?:sa\.Column\s*\(\s*)?["'](\w+)["'])?`)
	opNames     = map[string]string{"addfield": "add", "add_column": "add", "removefield": "remove", "drop_column": "remove", "alterfield": "change", "alter_column": "change",
		"renamefield": "rename", "createmodel": "create", "create_table": "create", "deletemodel": "delete", "drop_table": "delete", "renamemodel": "rename"}
)

// schemaOps reads what the added migrations do to tables: Django's, Alembic's
// and plain SQL's. Whatever it finds, the review's data model must account for.
func (t *reviewTree) schemaOps(ctx context.Context) []SchemaOp {
	var out []SchemaOp
	for _, f := range t.Files {
		if f.Status != "A" || f.Opaque || !schemaPathRe.MatchString(f.New) || testPathRe.MatchString(f.New) {
			continue
		}
		src, err := t.file(ctx, f.New, false)
		if err != nil {
			continue
		}
		text := strings.Join(src.Lines, "\n")
		line := func(at int) int { return 1 + strings.Count(text[:at], "\n") }
		if strings.HasSuffix(f.New, ".sql") {
			table := ""
			for i, l := range src.Lines {
				if strings.HasPrefix(strings.TrimSpace(l), "--") {
					continue
				}
				if m := sqlTableRe.FindStringSubmatch(l); m != nil {
					table = m[2]
					if op := strings.ToLower(m[1]); op != "alter" {
						out = append(out, SchemaOp{Op: map[string]string{"create": "create", "drop": "delete"}[op], Table: table, Path: f.New, Line: i + 1})
					}
				}
				for _, m := range sqlColumnRe.FindAllStringSubmatch(l, -1) {
					out = append(out, SchemaOp{Op: map[string]string{"add": "add", "drop": "remove", "alter": "change", "rename": "rename"}[strings.ToLower(m[1])], Table: table, Column: m[2], Path: f.New, Line: i + 1})
				}
			}
			continue
		}
		for _, m := range djangoOpRe.FindAllStringSubmatchIndex(text, -1) {
			op := SchemaOp{Op: opNames[strings.ToLower(text[m[2]:m[3]])], Path: f.New, Line: line(m[0])}
			whole := strings.Contains(text[m[2]:m[3]], "Model")
			for i, a := range djangoArgRe.FindAllStringSubmatch(text[m[4]:m[5]], 2) {
				switch {
				case a[1] == "model_name" || (a[1] == "name" && whole) || (a[1] == "old_name" && whole) || (a[1] == "" && i == 0):
					op.Table = a[2]
				case a[1] == "name" || a[1] == "old_name" || (a[1] == "" && i == 1 && !whole):
					op.Column = a[2]
				}
			}
			if op.Table != "" {
				out = append(out, op)
			}
		}
		for _, m := range alembicRe.FindAllStringSubmatchIndex(text, -1) {
			op := SchemaOp{Op: opNames[text[m[2]:m[3]]], Table: text[m[4]:m[5]], Path: f.New, Line: line(m[0])}
			if m[6] >= 0 && !strings.HasSuffix(text[m[2]:m[3]], "table") {
				op.Column = text[m[6]:m[7]]
			}
			out = append(out, op)
		}
	}
	return out
}
