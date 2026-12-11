package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Settings are kept in the database, so every machine that uses it shares them
// and every value is checked here, by whichever server writes it. A key with
// no row has its default. A new setting is one entry in settingDefs.

type SettingDef struct {
	// Group is the section of the form it is in; see settingGroups.
	Group string
	Key   string
	Label string
	// Kind is number (the default), list (comma-separated logins), bool (on or
	// off), choice (one of Options), model (a Claude model id, picked from the
	// known ones), agenttype (an agent type's slug) or prices (lines of a model id
	// and three prices).
	Kind    string
	Options []string
	Help    string
	// Unit follows the number in the form: "days".
	Unit    string
	Default string
	// Min and Max bound a whole number; ZeroMeans says what 0 stands for when
	// it is allowed.
	Min, Max  int
	ZeroMeans string
}

const (
	settingPRWindow         = "pr_window_days"
	settingPRStaleReview    = "pr_stale_review_days"
	settingBotLogins        = "bot_logins"
	settingClassifyTurns    = "classify_turns"
	settingClassifyModel    = "classify_model"
	settingReviewWatch      = "pr_review_watch"
	settingReviewType       = "pr_review_type"
	settingReviewIgnore     = "pr_review_ignore"
	settingCleanupPRDays    = "cleanup_pr_days"
	settingCodeReviewAuto   = "code_review_auto"
	settingCodeReviewOwn    = "code_review_auto_own"
	settingCodeReviewSettle = "code_review_settle"

	settingCodeReviewOwnSubmit       = "code_review_own_submit"
	settingCodeReviewOwnSend         = "code_review_own_send"
	settingCodeReviewColleagueSubmit = "code_review_colleague_submit"
	settingCodeReviewColleagueSend   = "code_review_colleague_send"
	// Left from before review templates: the built-in one starts from them.
	settingCodeReviewMaster      = "code_review_master"
	settingCodeReviewFinder      = "code_review_finder"
	settingCodeReviewCap         = "code_review_cap"
	settingCodeReviewCodexPrices = "code_review_codex_prices"
	settingCleanupDays           = "cleanup_days"
	settingRunAgents             = "run_agents"
	settingNotifyApproved        = "notify_approved"
	settingNotifyChanges         = "notify_changes_requested"
	settingNotifyComments        = "notify_commented"
	settingNotifyReview          = "notify_review_requested"
	settingNotifyAssigned        = "notify_assigned"
	settingNotifyStay            = "notify_stay"

	defaultClassifierModel = "claude-haiku-5-5"
)

// notifyGroup also holds the row that turns notifications on in this browser.
const notifyGroup = "Browser notifications"

// settingGroups is the order the form shows its sections in.
var settingGroups = []string{notifyGroup, "Agents", "Pull requests", "PR comment triage", ownReviewsGroup, colleagueReviewsGroup, "Code reviews", "Clean up", "Search"}

const (
	ownReviewsGroup       = "Code reviews: your own PRs"
	colleagueReviewsGroup = "Code reviews: colleagues' PRs"
)

var sendChoices = []string{"blocking", "blocking and should fix", "all"}

var settingDefs = []SettingDef{
	{Group: notifyGroup, Key: settingNotifyApproved, Label: "Someone approves your PR", Kind: "bool", Default: "on",
		Help: "Bots never count, here or below."},
	{Group: notifyGroup, Key: settingNotifyChanges, Label: "Someone requests changes on your PR", Kind: "bool", Default: "on"},
	{Group: notifyGroup, Key: settingNotifyComments, Label: "Someone reviews your PR with only comments", Kind: "bool", Default: "off"},
	{Group: notifyGroup, Key: settingNotifyReview, Label: "Someone asks for your review", Kind: "bool", Default: "on",
		Help: "Asked of you by name, not of a team. A draft counts once it is ready."},
	{Group: notifyGroup, Key: settingNotifyAssigned, Label: "Someone assigns you to a PR", Kind: "bool", Default: "on"},
	{Group: notifyGroup, Key: settingNotifyStay, Label: "Keep them on screen until you close them", Kind: "bool", Default: "off",
		Help: "Not every browser and system does."},
	{Group: "Agents", Key: settingRunAgents, Label: "Run new agents", Kind: "choice", Options: []string{"tmux", "iwork"}, Default: "tmux",
		Help: "tmux: each agent gets a window to work in. iwork: no terminal; you follow and answer it here. On one machine, IWORK_RUN_AGENTS in its iwork config wins."},
	{Group: "Agents", Key: settingClassifyTurns, Label: "Tell questions from reports", Kind: "bool", Default: "on",
		Help: "When a turn ends, Haiku reads its last message, and only a question counts as waiting for you. Off: every finished turn waits for you."},
	{Group: "Agents", Key: settingClassifyModel, Label: "Model that tells them apart", Kind: "model", Default: defaultClassifierModel,
		Help: "A small, fast model is enough: it only reads one message. Other takes any Claude model id."},
	{Group: "Pull requests", Key: settingPRWindow, Label: "Show PRs opened in the last", Unit: "days", Default: "7", Min: 0, Max: 365, ZeroMeans: "no limit",
		Help: "Older ones are folded away on the PR page, the badges and Now. Merged ones are listed this long, at most 30 days."},
	{Group: "Pull requests", Key: settingPRStaleReview, Label: "Needs attention when unreviewed for", Unit: "days", Default: "2", Min: 1, Max: 365,
		Help: "An open PR nobody was asked to review, or whose reviewers have not answered."},
	{Group: "Pull requests", Key: settingBotLogins, Label: "Also bots", Kind: "list", Default: "",
		Help: "GitHub logins to count as bots, beside those GitHub marks as bots and those ending in [bot]."},
	{Group: "PR comment triage", Key: settingReviewWatch, Label: "Triage new comments on your tasks' PRs", Kind: "bool", Default: "on",
		Help: "Once comments stop coming for 90 seconds, an agent sorts them into fix, decline or a question for you, and hands that to the task's agent after its turn."},
	{Group: "PR comment triage", Key: settingReviewType, Label: "Agent type that triages", Kind: "agenttype", Default: "pr-comment-analyzer",
		Help: "One of the types on the Agents page, where its instructions, model and effort are set. It runs read-only on Claude Code."},
	{Group: "PR comment triage", Key: settingReviewIgnore, Label: "Ignore comments from", Kind: "list", Default: "codecov[bot], dependabot[bot], renovate[bot], vercel[bot], netlify[bot], changeset-bot[bot]",
		Help: "Logins whose comments are status reports, not review. github-actions is left out on purpose: its schema-diff comment flags breaking changes."},
	{Group: ownReviewsGroup, Key: settingCodeReviewOwn, Label: "Review your own PRs when they open", Kind: "bool", Default: "off",
		Help: "Those opened after you turn this on; a draft once it is ready. Starting a review sends nothing: you hand what it finds to the PR's agent, unless the next setting does."},
	{Group: ownReviewsGroup, Key: settingCodeReviewOwnSubmit, Label: "Hand the findings to the PR's agent by itself", Kind: "bool", Default: "off",
		Help: "Only on reviews iwork started by itself for a PR it covers, and only those that start after you turn this on. When the review is ready, and again when an update finds something new, the new findings of the kinds chosen below that have a comment are written into a document in the PR's task, and its agent is told to read it and fix each one. Nothing is posted on GitHub. It leaves alone a PR you chose a verdict for, wrote a summary for or ticked a finding on, and findings you dismissed or that were sent before. One that fails is not tried again."},
	{Group: ownReviewsGroup, Key: settingCodeReviewOwnSend, Label: "Findings it hands over", Kind: "choice", Options: sendChoices, Default: "blocking and should fix",
		Help: "All includes questions."},
	{Group: colleagueReviewsGroup, Key: settingCodeReviewAuto, Label: "Review a colleague's PR when you are asked for one", Kind: "bool", Default: "off",
		Help: "Asked of you by name, after you turn this on. It is ready when you open it, with the other PRs of the same change. Starting a review posts nothing on GitHub; only the next setting does."},
	{Group: colleagueReviewsGroup, Key: settingCodeReviewColleagueSubmit, Label: "Post the findings on GitHub by itself", Kind: "bool", Default: "off",
		Help: "Only on reviews iwork started by itself because you were asked, and only those that start after you turn this on. When the review is ready, and again after an update only once your review is requested again, the new findings of the kinds chosen below that have a comment are posted under your GitHub account as a review with comments, without you reading them first; an @name in them is put in code so nobody is notified. It never approves and never requests changes. It leaves alone a PR you chose a verdict for, wrote a summary for or ticked a finding on, and findings you dismissed or that were sent before. One that fails is not tried again."},
	{Group: colleagueReviewsGroup, Key: settingCodeReviewColleagueSend, Label: "Findings it posts", Kind: "choice", Options: sendChoices, Default: "blocking and should fix",
		Help: "All includes questions."},
	{Group: "Code reviews", Key: settingCodeReviewSettle, Label: "Wait before starting one", Unit: "minutes", Default: "10", Min: 1, Max: 240,
		Help: "Counted from the newest PR of the change, so its other PRs join the same review. PRs are one change when one author opened them in different repositories with a shared branch or ticket, or when a description links a PR by its author or one you are asked to review. With Tell questions from reports on, Haiku reads a PR's description, when it has one, beside that author's other recent PRs."},
	{Group: "Code reviews", Key: settingCodeReviewCap, Label: "Stop an agent's turn after", Unit: "dollars", Default: "10", Min: 0, Max: 500, ZeroMeans: "no limit",
		Help: "At API list prices: a brake for a run gone wrong. A review usually costs a few dollars."},
	{Group: "Code reviews", Key: settingCodeReviewCodexPrices, Label: "Codex prices", Kind: "prices",
		Default: "gpt-6.2-sol 2.00 0.10 10.00\ngpt-6-luna 0.10 0.01 0.50",
		Help:    "Codex reports tokens, not dollars. One model per line: model, then dollars per million input, cached input and output tokens. A Codex turn on a model not listed shows its tokens without a cost."},
	{Group: "Clean up", Key: settingCleanupPRDays, Label: "Offer a task whose PRs are all closed after", Unit: "days", Default: "3", Min: 1, Max: 365,
		Help: "Counted from its last activity, and only with no agent working or waiting on you and no open question."},
	{Group: "Clean up", Key: settingCleanupDays, Label: "Offer a task with no PR after", Unit: "days", Default: "2", Min: 1, Max: 365,
		Help: "Often an investigation; its report stays readable once archived."},
	{Group: "Search", Key: settingSearchLogDays, Label: "Keep the search log for", Unit: "days", Default: "90", Min: 0, Max: 3650, ZeroMeans: "off",
		Help: "Every search by an agent, the assistant or you, on the Search log page."},
}

func settingDef(key string) (SettingDef, bool) {
	for _, d := range settingDefs {
		if d.Key == key {
			return d, true
		}
	}
	return SettingDef{}, false
}

// normalize is the value as it is stored, or why it is refused.
func (d SettingDef) normalize(v string) (string, error) {
	v = strings.TrimSpace(v)
	switch d.Kind {
	case "list":
		return normalizeLogins(d.Label, v)
	case "bool":
		switch strings.ToLower(v) {
		case "on", "1", "true":
			return "on", nil
		case "off", "0", "false":
			return "off", nil
		}
		return "", invalidf("%s must be on or off", d.Label)
	case "choice":
		for _, o := range d.Options {
			if strings.EqualFold(v, o) {
				return o, nil
			}
		}
		return "", invalidf("%s is one of %s", d.Label, strings.Join(d.Options, ", "))
	case "agenttype":
		if v == "" {
			return d.Default, nil
		}
		if !slugRe.MatchString(v) {
			return "", invalidf("%s: '%s' is not an agent type", d.Label, v)
		}
		return v, nil
	case "prices":
		var lines []string
		for _, line := range strings.Split(v, "\n") {
			model, _, err := parseCodexPriceLine(line)
			if err != nil {
				return "", invalidf("%s: %v; each line is a model id, then dollars per million input, cached input and output tokens", d.Label, err)
			}
			if model != "" {
				lines = append(lines, strings.Join(strings.Fields(line), " "))
			}
		}
		return strings.Join(lines, "\n"), nil
	case "model":
		if v == "" {
			return d.Default, nil
		}
		if !modelIDRe.MatchString(v) {
			return "", invalidf("%s: '%s' is not a model id", d.Label, v)
		}
		return v, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return "", invalidf("%s must be a whole number of %s", d.Label, d.Unit)
	}
	if n < d.Min || n > d.Max {
		if d.Min == 0 && d.ZeroMeans != "" {
			return "", invalidf("%s must be between %d and %d %s (0 is %s)", d.Label, d.Min, d.Max, d.Unit, d.ZeroMeans)
		}
		return "", invalidf("%s must be between %d and %d %s", d.Label, d.Min, d.Max, d.Unit)
	}
	return strconv.Itoa(n), nil
}

var modelIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:\[\]-]{0,79}$`)

var loginRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*(\[bot\])?$`)

// normalizeLogins is a comma-separated list of GitHub logins, lower case and
// each once.
func normalizeLogins(label, v string) (string, error) {
	var out []string
	seen := map[string]bool{}
	for _, l := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' }) {
		if !loginRe.MatchString(l) || len(l) > 60 {
			return "", invalidf("%s: '%s' is not a GitHub login", label, l)
		}
		l = strings.ToLower(l)
		if !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
	}
	if len(out) > 100 {
		return "", invalidf("%s: at most 100 logins", label)
	}
	return strings.Join(out, ", "), nil
}

// apiSetting is one setting's value, for the CLI.
func (s *Server) apiSetting(w http.ResponseWriter, r *http.Request) {
	// One never set is not found, so the caller can choose by what it knows of
	// its own machine, such as whether tmux is there.
	if v, ok := s.store.settingValues(r.Context())[r.PathValue("key")]; ok {
		writeText(w, http.StatusOK, v)
		return
	}
	fail(w, ErrNotFound, "setting")
}

// settingSection is one heading of the form and the settings under it.
type settingSection struct {
	Name     string
	Settings []Setting
}

func settingSections(all []Setting) []settingSection {
	var out []settingSection
	for _, g := range settingGroups {
		sec := settingSection{Name: g}
		for _, s := range all {
			if s.Group == g {
				sec.Settings = append(sec.Settings, s)
			}
		}
		if len(sec.Settings) > 0 {
			out = append(out, sec)
		}
	}
	return out
}

// Setting is a setting as the form shows it.
type Setting struct {
	SettingDef
	Value     string
	IsDefault bool
	// Opts are a picker's choices, for a model or an agent type.
	Opts []opt
}

func (s *Store) settingValues(ctx context.Context) map[string]string {
	out := map[string]string{}
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM settings`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if rows.Scan(&k, &v) == nil {
			out[k] = v
		}
	}
	return out
}

// Settings lists every setting with its value, in the order the form shows.
func (s *Store) Settings(ctx context.Context) []Setting {
	stored := s.settingValues(ctx)
	out := make([]Setting, 0, len(settingDefs))
	for _, d := range settingDefs {
		v, ok := stored[d.Key]
		if !ok {
			v = d.Default
		}
		out = append(out, Setting{SettingDef: d, Value: v, IsDefault: v == d.Default})
	}
	return out
}

// settingsOn are the keys of the bool settings that are on.
func (s *Store) settingsOn(ctx context.Context) map[string]bool {
	out := map[string]bool{}
	for _, st := range s.Settings(ctx) {
		out[st.Key] = st.Kind == "bool" && st.Value == "on"
	}
	return out
}

// SetSettings validates every value before writing any, so a form with one
// bad number changes nothing. Values equal to the default are stored as no row.
func (s *Store) SetSettings(ctx context.Context, values map[string]string) error {
	clean := map[string]string{}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		d, ok := settingDef(k)
		if !ok {
			return invalidf("no setting '%s'", k)
		}
		v, err := d.normalize(values[k])
		if err != nil {
			return err
		}
		clean[k] = v
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		changed := false
		for _, k := range keys {
			d, _ := settingDef(k)
			var old string
			err := tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, k).Scan(&old)
			switch {
			case err == sql.ErrNoRows:
				old = d.Default
			case err != nil:
				return err
			}
			if old == clean[k] {
				continue
			}
			changed = true
			if clean[k] == d.Default {
				_, err = tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, k)
			} else {
				_, err = tx.ExecContext(ctx, `INSERT INTO settings(key, value, updated_at, updated_on) VALUES(?,?,?,?)
					ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at, updated_on = excluded.updated_on`,
					k, clean[k], s.at(), nullable(s.Self))
			}
			if err != nil {
				return err
			}
		}
		if !changed {
			return nil
		}
		return s.change(ctx, tx, "settings", "", "")
	})
}

// PRSettings are the settings the pull request views read.
type PRSettings struct {
	// WindowDays is how recently a PR was opened to be listed; 0 lists all.
	WindowDays int
	// StaleReviewDays is how long an open PR with no review waits before it
	// needs attention.
	StaleReviewDays int
	// Bots are logins to treat as bots, in lower case, besides those GitHub
	// types as bots.
	Bots []string
}

func (p PRSettings) botSet() map[string]bool {
	out := map[string]bool{}
	for _, b := range p.Bots {
		out[b] = true
	}
	return out
}

func (s *Store) PRSettings(ctx context.Context) PRSettings {
	stored := s.settingValues(ctx)
	get := func(key string) int {
		d, _ := settingDef(key)
		v, ok := stored[key]
		if !ok {
			v = d.Default
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			n, _ = strconv.Atoi(d.Default)
		}
		return n
	}
	set := PRSettings{WindowDays: get(settingPRWindow), StaleReviewDays: get(settingPRStaleReview)}
	for _, l := range strings.Split(stored[settingBotLogins], ",") {
		if l = strings.TrimSpace(l); l != "" {
			set.Bots = append(set.Bots, l)
		}
	}
	return set
}

type ReviewSettings struct {
	On        bool
	AgentType string
	Ignore    []string
}

func (s *Store) ReviewSettings(ctx context.Context) ReviewSettings {
	stored := s.settingValues(ctx)
	get := func(key string) string {
		if v, ok := stored[key]; ok {
			return v
		}
		d, _ := settingDef(key)
		return d.Default
	}
	set := ReviewSettings{On: get(settingReviewWatch) != "off", AgentType: strings.TrimSpace(get(settingReviewType))}
	for _, l := range strings.Split(get(settingReviewIgnore), ",") {
		if l = strings.TrimSpace(l); l != "" {
			set.Ignore = append(set.Ignore, l)
		}
	}
	return set
}

type CleanupSettings struct {
	PRDays, NoPRDays int
}

func (s *Store) CleanupSettings(ctx context.Context) CleanupSettings {
	stored := s.settingValues(ctx)
	get := func(key string) int {
		d, _ := settingDef(key)
		v, ok := stored[key]
		if !ok {
			v = d.Default
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			n, _ = strconv.Atoi(d.Default)
		}
		return n
	}
	return CleanupSettings{PRDays: get(settingCleanupPRDays), NoPRDays: get(settingCleanupDays)}
}

// ClassifySettings are the settings the turn classifier reads.
type ClassifySettings struct {
	Enabled bool
	Model   string
}

func (s *Store) ClassifySettings(ctx context.Context) ClassifySettings {
	stored := s.settingValues(ctx)
	get := func(key string) string {
		if v, ok := stored[key]; ok {
			return v
		}
		d, _ := settingDef(key)
		return d.Default
	}
	return ClassifySettings{Enabled: get(settingClassifyTurns) != "off", Model: get(settingClassifyModel)}
}

// WindowLabel is how the window reads in a sentence: "the last 7 days", or "any time".
func (p PRSettings) WindowLabel() string {
	switch p.WindowDays {
	case 0:
		return "any time"
	case 1:
		return "the last day"
	}
	return fmt.Sprintf("the last %d days", p.WindowDays)
}

// codexPrices is the Codex prices setting as stored, or its default.
func (s *Store) codexPrices(ctx context.Context) string {
	if v, ok := s.settingValues(ctx)[settingCodeReviewCodexPrices]; ok {
		return v
	}
	d, _ := settingDef(settingCodeReviewCodexPrices)
	return d.Default
}
