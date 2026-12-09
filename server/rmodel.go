package main

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// A column's type is read from the model's definition where iwork can (Django),
// so the page shows what the code says; elsewhere it is the agent's word for it.

var (
	classNameRe  = regexp.MustCompile(`^[A-Za-z_]\w*$`)
	fieldCallRe  = regexp.MustCompile(`^(?:\w+\.)*(\w+(?:Field|Key))\s*\(`)
	fieldArgRe   = regexp.MustCompile(`(?s)^(\w+)\s*=\s*(.+)$`)
	plainValueRe = regexp.MustCompile(`^(?:-?[\w.]+|"[^"]*"|'[^']*')$`)
	fieldTypes   = map[string]string{"BooleanField": "boolean", "NullBooleanField": "boolean, may be empty", "CharField": "text", "TextField": "text", "SlugField": "text", "EmailField": "text", "URLField": "text",
		"IntegerField": "integer", "SmallIntegerField": "integer", "BigIntegerField": "integer", "PositiveIntegerField": "integer", "PositiveSmallIntegerField": "integer", "PositiveBigIntegerField": "integer",
		"AutoField": "integer", "BigAutoField": "integer", "FloatField": "float", "DecimalField": "decimal", "DateField": "date", "DateTimeField": "date and time", "TimeField": "time", "DurationField": "duration",
		"UUIDField": "uuid", "JSONField": "json", "BinaryField": "binary", "FileField": "file", "ImageField": "file", "ArrayField": "list",
		"ForeignKey": "link to ", "OneToOneField": "one-to-one link to ", "ManyToManyField": "links to many "}
)

type classAt struct {
	Path string
	Line int
}

// classes finds where the Python classes of these names are defined.
func (t *reviewTree) classes(ctx context.Context, names []string, old bool) map[string][]classAt {
	names = slices.DeleteFunc(slices.Clone(names), func(n string) bool { return !classNameRe.MatchString(n) })
	if len(names) == 0 {
		return nil
	}
	slices.Sort(names)
	names = slices.Compact(names)
	commit := t.Head
	if old {
		commit = t.Base
	}
	key := commit + " " + strings.Join(names, " ")
	t.mu.Lock()
	out, ok := t.classAt[key]
	t.mu.Unlock()
	if ok {
		return out
	}
	out = map[string][]classAt{}
	// No match is an error to git too, and leaves nothing to read.
	b, _ := gitRead(context.WithoutCancel(ctx), t.Dir, nil, "grep", "-z", "-n", "-E", "^class ("+strings.Join(names, "|")+")[(:]", commit, "--", "*.py")
	for _, l := range strings.Split(string(b), "\n") {
		p := strings.SplitN(l, "\x00", 3)
		if len(p) != 3 {
			continue
		}
		path := strings.TrimPrefix(p[0], commit+":")
		n, _ := strconv.Atoi(p[1])
		name, _, _ := strings.Cut(strings.TrimPrefix(p[2], "class "), "(")
		name = strings.TrimRight(name, ": \r")
		if n > 0 && !testPathRe.MatchString(path) {
			out[name] = append(out[name], classAt{path, n})
		}
	}
	t.mu.Lock()
	if t.classAt == nil {
		t.classAt = map[string]map[string][]classAt{}
	}
	t.classAt[key] = out
	t.mu.Unlock()
	return out
}

// columnType is a column's type in one of these classes, or nothing when none
// has it or they disagree. The class in the file prefer wins.
func (t *reviewTree) columnType(ctx context.Context, at []classAt, prefer, column string, old bool) string {
	found := ""
	for _, c := range at {
		src, err := t.file(ctx, c.Path, old)
		if err != nil {
			continue
		}
		typ := modelField(src.Lines, c.Line, column)
		switch {
		case typ == "":
		case c.Path == prefer:
			return typ
		case found != "" && found != typ:
			return ""
		default:
			found = typ
		}
	}
	return found
}

// modelField reads a field of the Django model whose class starts on line at.
func modelField(lines []string, at int, column string) string {
	if !classNameRe.MatchString(column) {
		return ""
	}
	start := regexp.MustCompile(`^\s+` + column + `\s*(?::[^=]+)?=\s*(.*)$`)
	for i := at; i < len(lines); i++ {
		l := lines[i]
		if l != "" && !strings.ContainsAny(l[:1], " \t\r#)") {
			return ""
		}
		if m := start.FindStringSubmatch(l); m != nil {
			return fieldType(strings.Join(append([]string{m[1]}, lines[i+1:min(len(lines), i+60)]...), "\n"))
		}
	}
	return ""
}

// Kind.choices, or Kind.choices() where a project's own base class has it.
var choicesRe = regexp.MustCompile(`^(?:\w+\.)*(\w+)\.choices(?:\(\))?$`)

var fieldLineRe = regexp.MustCompile(`^(\s+)(\w+)\s*(?::[^=]+)?=\s*((?:\w+\.)*\w+(?:Field|Key)\s*\(.*)$`)

// modelFields are the fields a Django model's class defines, in order, with
// their types: what a new table holds, beyond what the agent listed.
func modelFields(lines []string, at int) []TableColumn {
	var out []TableColumn
	indent := ""
	for i := at; i < len(lines); i++ {
		l := lines[i]
		if l != "" && !strings.ContainsAny(l[:1], " \t\r#)") {
			break
		}
		m := fieldLineRe.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		// These have no column: a join table, or nothing stored.
		if f := fieldCallRe.FindStringSubmatch(m[3]); f == nil || f[1] == "ManyToManyField" || f[1] == "GenericForeignKey" {
			continue
		}
		// Fields sit at the class's own indent, not inside its Meta.
		if indent == "" {
			indent = m[1]
		}
		if m[1] != indent {
			continue
		}
		code := strings.Join(append([]string{m[3]}, lines[i+1:min(len(lines), i+60)]...), "\n")
		out = append(out, TableColumn{Name: m[2], Type: fieldType(code)})
	}
	return out
}

// fieldType puts a Django field into words: decimal(14,4), may be empty.
func fieldType(code string) string {
	m := fieldCallRe.FindStringSubmatch(code)
	if m == nil {
		return ""
	}
	args, ok := callArgs(code[len(m[0]):])
	if !ok {
		return ""
	}
	named, first := map[string]string{}, ""
	for i, a := range args {
		if kv := fieldArgRe.FindStringSubmatch(a); kv != nil {
			named[kv[1]] = strings.TrimSpace(kv[2])
		} else if i == 0 {
			first = a
		}
	}
	typ, known := fieldTypes[m[1]]
	switch {
	case !known:
		typ = m[1]
	case strings.HasSuffix(typ, " to ") || strings.HasSuffix(typ, " many "):
		to := strings.Trim(first, `"'`)
		if to == "" {
			to = strings.Trim(named["to"], `"'`)
		}
		to = to[strings.LastIndexByte(to, '.')+1:]
		if to == "self" {
			to = "itself"
		}
		if !classNameRe.MatchString(to) {
			return ""
		}
		typ += to
	case typ == "decimal" && named["max_digits"] != "":
		typ += "(" + named["max_digits"] + "," + named["decimal_places"] + ")"
	case typ == "text" && named["max_length"] != "":
		typ += "(" + named["max_length"] + ")"
	}
	if m := choicesRe.FindStringSubmatch(named["choices"]); m != nil {
		typ += ", one of " + m[1]
	}
	if named["null"] == "True" {
		typ += ", may be empty"
	}
	if named["unique"] == "True" {
		typ += ", unique"
	}
	d := named["default"]
	if d == "" {
		d = named["db_default"]
	}
	if plainValueRe.MatchString(d) && d != "None" {
		if d == "True" || d == "False" {
			d = strings.ToLower(d)
		}
		typ += ", default " + d
	}
	return typ
}

// callArgs splits a call's arguments, from just after its opening bracket.
func callArgs(s string) ([]string, bool) {
	var out []string
	var b strings.Builder
	end := func() {
		if a := strings.TrimSpace(b.String()); a != "" {
			out = append(out, a)
		}
		b.Reset()
	}
	depth, quote := 1, byte(0)
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case quote != 0:
			if ch == '\\' && i+1 < len(s) {
				b.WriteByte(ch)
				i++
				ch = s[i]
			} else if ch == quote {
				quote = 0
			}
		case ch == '"' || ch == '\'':
			quote = ch
		case ch == '#':
			for i+1 < len(s) && s[i+1] != '\n' {
				i++
			}
			continue
		case strings.IndexByte("([{", ch) >= 0:
			depth++
		case strings.IndexByte(")]}", ch) >= 0:
			if depth--; depth == 0 {
				end()
				return out, true
			}
		case ch == ',' && depth == 1:
			end()
			continue
		}
		b.WriteByte(ch)
	}
	return nil, false
}

// typeColumns puts the types the code gives into an overview's columns. A
// column that changes shows both, where they differ.
func (s *Server) typeColumns(ctx context.Context, c CodeReview, tables []TableChange) {
	class := func(t TableChange) string { return t.Name[strings.LastIndexByte(t.Name, '.')+1:] }
	for _, p := range c.PRs {
		var names []string
		for _, t := range tables {
			if q, ok := c.pr(t.PR); ok && q.Ref() == p.Ref() {
				names = append(names, class(t))
			}
		}
		if len(names) == 0 {
			continue
		}
		tree, err := s.reviewTree(ctx, p)
		if err != nil {
			continue
		}
		for i := range tables {
			t := &tables[i]
			if q, ok := c.pr(t.PR); !ok || q.Ref() != p.Ref() {
				continue
			}
			path := ""
			if t.Code != nil {
				path = t.Code.Path
			}
			read := func(column string, old bool) string {
				return tree.columnType(ctx, tree.classes(ctx, names, old)[class(*t)], path, column, old)
			}
			if t.Status == "new" {
				t.Columns, t.More = withModelFields(ctx, tree, tree.classes(ctx, names, false)[class(*t)], path, t.Columns, t.More)
			}
			for j := range t.Columns {
				k := &t.Columns[j]
				typ := ""
				switch {
				case k.Change == "removed" || t.Status == "removed":
					typ = read(k.Name, true)
				case k.Change == "changed":
					typ = read(k.Name, false)
					if was := read(k.Name, true); was != "" && typ != "" && was != typ {
						typ = was + " → " + typ
					}
				default:
					typ = read(k.Name, false)
				}
				if typ != "" {
					k.Type = tree.withChoices(ctx, typ, k.Change == "removed" || t.Status == "removed")
				}
			}
		}
	}
}

// withModelFields adds to a new table's columns the fields of its model that
// the agent did not list, so the page shows the whole table; what it counted
// as more is then shown instead.
func withModelFields(ctx context.Context, tree *reviewTree, at []classAt, prefer string, cols []TableColumn, more int) ([]TableColumn, int) {
	// Of two classes of the name, only the one in the file the agent pointed
	// at can be trusted to be this table.
	if i := slices.IndexFunc(at, func(c classAt) bool { return c.Path == prefer }); i >= 0 {
		at = at[i : i+1]
	} else if len(at) != 1 {
		return cols, more
	}
	src, err := tree.file(ctx, at[0].Path, false)
	if err != nil {
		return cols, more
	}
	fields := modelFields(src.Lines, at[0].Line)
	listed := map[string]bool{}
	for _, k := range cols {
		// "origin / return_url", "bill_id", "BillCollection.origin".
		for _, n := range listedNameRe.FindAllString(k.Name, -1) {
			listed[columnKey(n)] = true
		}
	}
	change := "added"
	if len(cols) > 0 {
		change = cols[0].Change
	}
	added := 0
	for _, f := range fields {
		if !listed[columnKey(f.Name)] {
			f.Change = change
			cols = append(cols, f)
			added++
		}
	}
	return cols, max(more-added, 0)
}

var listedNameRe = regexp.MustCompile(`\w+`)

// columnKey is a column's name as a field and its column both give it.
func columnKey(n string) string {
	return strings.TrimSuffix(strings.ToLower(n), "_id")
}

var (
	oneOfRe       = regexp.MustCompile(`one of (\w+)`)
	choiceValueRe = regexp.MustCompile(`^(\s+)[A-Z][A-Z0-9_]*\s*=\s*(?:"([^"]*)"|'([^']*)')`)
)

// withChoices names the values behind "one of Kind": the string constants
// Kind's class defines, as Django's TextChoices and hand-made choice classes
// both do.
func (t *reviewTree) withChoices(ctx context.Context, typ string, old bool) string {
	return oneOfRe.ReplaceAllStringFunc(typ, func(s string) string {
		name := oneOfRe.FindStringSubmatch(s)[1]
		at := t.classes(ctx, []string{name}, old)[name]
		if len(at) != 1 {
			return s
		}
		src, err := t.file(ctx, at[0].Path, old)
		if err != nil {
			return s
		}
		var values []string
		indent := ""
		for _, l := range src.Lines[min(at[0].Line, len(src.Lines)):] {
			if l != "" && !strings.ContainsAny(l[:1], " \t\r#)") {
				break
			}
			m := choiceValueRe.FindStringSubmatch(l)
			if m == nil {
				continue
			}
			if indent == "" {
				indent = m[1]
			}
			if m[1] == indent {
				values = append(values, m[2]+m[3])
			}
		}
		if len(values) == 0 || len(values) > 20 {
			return s
		}
		return "one of " + strings.Join(values, " | ")
	})
}

// shortType is a type as the diagram has room for it: as it will be, without
// its rules, except the values it may take.
func shortType(t string) string {
	if i := strings.LastIndex(t, " → "); i >= 0 {
		t = t[i+len(" → "):]
	}
	if _, v, ok := strings.Cut(t, "one of "); ok && strings.Contains(v, " | ") {
		v, _, _ = strings.Cut(v, ", ")
		return cutRunes(v, 30)
	}
	t, _, _ = strings.Cut(t, ", ")
	return cutRunes(t, 22)
}
