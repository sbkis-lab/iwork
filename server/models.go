package main

import (
	"bufio"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// claudeModels are the Claude Code models offered by name wherever a model is
// chosen.
var claudeModels = []modelChoice{{"claude-sonnet-5-5", "Sonnet 5.5"}, {"claude-opus-5-5", "Opus 5.5"},
	{"claude-haiku-5-5", "Haiku 5.5"}, {"claude-fable-5-2", "Fable 5.2"}}

// otherModel is the picker's choice that takes a model id typed by hand.
const otherModel = "__other"

// modelCatalog is what each agent CLI can be given. Codex's models are not
// listed anywhere iwork can rely on, so they are the ones this machine's Codex
// is set to and has run lately.
type modelCatalog struct {
	mu    sync.Mutex
	at    time.Time
	codex []modelChoice
}

func (c *modelCatalog) get(codexDir string) map[string][]modelChoice {
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.at) > 10*time.Minute {
		c.codex, c.at = codexModels(codexDir), time.Now()
	}
	return map[string][]modelChoice{"claude": claudeModels, "codex": c.codex}
}

var codexModelRe = regexp.MustCompile(`"model"\s*:\s*"([A-Za-z0-9][A-Za-z0-9._:/-]{0,80})"`)

// codexModels are the configured default (config.toml next to the sessions
// folder, or CODEX_HOME's) and the models in the newest session files.
func codexModels(sessions string) []modelChoice {
	seen := map[string]bool{}
	var out []modelChoice
	add := func(id, label string) {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, modelChoice{id, label})
		}
	}
	home := os.Getenv("CODEX_HOME")
	if home == "" && sessions != "" {
		home = filepath.Dir(sessions)
	}
	if b, err := os.ReadFile(filepath.Join(home, "config.toml")); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if k, v, ok := strings.Cut(l, "="); ok && strings.TrimSpace(k) == "model" {
				id := strings.Trim(strings.TrimSpace(v), "\"'")
				add(id, id+" (your Codex default)")
				break
			}
		}
	}
	type file struct {
		path string
		mod  time.Time
	}
	var files []file
	if sessions != "" {
		_ = filepath.WalkDir(sessions, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasSuffix(p, ".jsonl") {
				if info, err := d.Info(); err == nil {
					files = append(files, file{p, info.ModTime()})
				}
			}
			return nil
		})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	for i, f := range files {
		if i >= 40 {
			break
		}
		fh, err := os.Open(f.path)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(fh)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for n := 0; n < 200 && sc.Scan(); n++ {
			if m := codexModelRe.FindSubmatch(sc.Bytes()); m != nil {
				add(string(m[1]), string(m[1]))
			}
		}
		fh.Close()
	}
	return out
}

// pickModelOpts are a model picker's choices for one agent CLI: a first one
// that leaves it to the config, the models known for that CLI, the current one
// if it is none of them, and Other for an id typed by hand.
func pickModelOpts(models []modelChoice, current, blank string) []opt {
	out := []opt{{"", blank, current == ""}}
	known := current == ""
	for _, m := range models {
		out = append(out, opt{m.ID, m.Label, m.ID == current})
		known = known || m.ID == current
	}
	if !known {
		out = append(out, opt{current, current, true})
	}
	return append(out, opt{otherModel, "Other…", false})
}

// modelsJSON is every CLI's choices for the picker to switch between when the
// agent changes; "" (the config's agent) lists Claude's.
func modelsJSON(cat map[string][]modelChoice) string {
	m := map[string][][2]string{}
	for agent, ms := range cat {
		for _, c := range ms {
			m[agent] = append(m[agent], [2]string{c.ID, c.Label})
		}
	}
	m[""] = m["claude"]
	b, _ := json.Marshal(m)
	return string(b)
}

// formModel is the model a form chose: the picker's value, or what was typed
// when it says Other.
func formModel(get func(string) string) string {
	v := strings.TrimSpace(get("model"))
	if v == otherModel {
		return strings.TrimSpace(get("model_other"))
	}
	return v
}
