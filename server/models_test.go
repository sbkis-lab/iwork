package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestCodexModelsAreTheConfiguredAndRecentOnes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", "")
	sessions := filepath.Join(home, "sessions", "2026", "12")
	if err := os.MkdirAll(sessions, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(p, s string) {
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(home, "config.toml"), "model_reasoning_effort = \"medium\"\nmodel = \"gpt-6.1-sol\"\n")
	write(filepath.Join(sessions, "a.jsonl"), "{\"type\":\"turn_context\",\"payload\":{\"model\":\"gpt-6.1-sol\"}}\n{\"payload\":{\"model\":\"gpt-6-mini\"}}\n")

	got := codexModels(filepath.Join(home, "sessions"))
	want := []modelChoice{{"gpt-6.1-sol", "gpt-6.1-sol (your Codex default)"}, {"gpt-6-mini", "gpt-6-mini"}}
	if !slices.Equal(got, want) {
		t.Errorf("codex models: %v, want %v", got, want)
	}
	if got := codexModels(filepath.Join(t.TempDir(), "none")); len(got) != 0 {
		t.Errorf("no codex: %v", got)
	}
}

func TestModelPickerKeepsAnUnlistedModelAndOffersOther(t *testing.T) {
	values := func(opts []opt) (v []string, on string) {
		for _, o := range opts {
			v = append(v, o.Value)
			if o.On {
				on = o.Value
			}
		}
		return v, on
	}
	v, on := values(pickModelOpts(claudeModels, "", "config default"))
	if on != "" || v[1] != "claude-sonnet-5-5" || v[len(v)-1] != otherModel {
		t.Errorf("blank: %v on %q", v, on)
	}
	v, on = values(pickModelOpts(claudeModels, "claude-opus-4-1", "config default"))
	if on != "claude-opus-4-1" || !slices.Contains(v, otherModel) {
		t.Errorf("unlisted: %v on %q", v, on)
	}

	form := map[string]string{"model": otherModel, "model_other": " claude-opus-4-1 "}
	if got := formModel(func(k string) string { return form[k] }); got != "claude-opus-4-1" {
		t.Errorf("other: %q", got)
	}
	form = map[string]string{"model": "claude-haiku-5-5", "model_other": "ignored"}
	if got := formModel(func(k string) string { return form[k] }); got != "claude-haiku-5-5" {
		t.Errorf("picked: %q", got)
	}
}

func TestSpawnTakesAnyWellFormedModel(t *testing.T) {
	for model, ok := range map[string]bool{"claude-opus-4-1": true, "claude-sonnet-5-5[1m]": true, "gpt-6.1-sol": true, "two words": false, "-x": false} {
		err := SpawnRequest{Branch: "fix/x", Repos: []string{"api"}, Model: model}.validate()
		if (err == nil) != ok {
			t.Errorf("%q: %v", model, err)
		}
	}
}
