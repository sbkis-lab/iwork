package main

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Settings are kept in the database, so every machine that uses it shares them
// and every value is checked here, by whichever server writes it. A key with
// no row has its default. A new setting is one entry in settingDefs.

type SettingDef struct {
	Key   string
	Label string
	// Kind is number (the default), list (comma-separated logins), bool (on or
	// off) or text.
	Kind string
	Help string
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
	settingCodeReviewMaster = "code_review_master"
	settingCodeReviewFinder = "code_review_finder"
	settingCodeReviewCap    = "code_review_cap"
	settingCleanupDays      = "cleanup_days"

	defaultClassifierModel = "claude-haiku-5-5"
)

var settingDefs = []SettingDef{
	{Key: settingPRWindow, Label: "PR window", Unit: "days", Default: "7", Min: 0, Max: 365, ZeroMeans: "no limit",
		Help: "Pull requests opened longer ago than this are left out of the PR page, the sidebar badge, Now's counter and its inbox, each with a line that shows the older ones. Merged ones are listed for this long, at most 30 days."},
	{Key: settingPRStaleReview, Label: "Open without review needs attention after", Unit: "days", Default: "2", Min: 1, Max: 365,
		Help: "An open pull request nobody has been asked to review, or whose reviewers have not answered, is listed as needing attention once it has waited this long."},
	{Key: settingBotLogins, Label: "Treat these logins as bots", Kind: "list", Default: "",
		Help: "Comma-separated GitHub logins. Accounts GitHub types as bots, and logins ending in [bot], are always treated so; list GitHub Apps that show up as users here. Bots' reviews are counted apart from people's."},
	{Key: settingClassifyTurns, Label: "Classify finished turns with Claude (Haiku)", Kind: "bool", Default: "on",
		Help: "When an agent's turn ends, Claude Code on this machine reads its last message to tell a question for you from a report, a finished job or a wait on something else, and only questions count as waiting for you. Off, every finished turn is waiting for you, except where the agent said otherwise (iwork ask, iwork waiting), your own input was the last thing in the session, or its pull request is waiting on CI or a review."},
	{Key: settingSearchLogDays, Label: "Keep the search log for", Unit: "days", Default: "90", Min: 0, Max: 3650, ZeroMeans: "off",
		Help: "Every search an agent, the assistant or you make is logged on the Search log page, to see how search gets used. Entries older than this are deleted. 0 turns the log off: nothing is recorded and what is there is deleted."},
	{Key: settingClassifyModel, Label: "Model that classifies them", Kind: "text", Default: defaultClassifierModel,
		Help: "The Claude model id the classification runs on."},
	{Key: settingReviewWatch, Label: "Triage new PR comments for the task's agent", Kind: "bool", Default: "on",
		Help: "This machine watches the open pull requests of its active tasks: every minute while one has news, every five otherwise. New comments are collected until they stop for 90 seconds, then an agent triages them in the task's worktree (fix, decline, or a question for you) and its findings are handed to the task's agent after its current turn. The PR feedback page shows each one as it goes."},
	{Key: settingReviewType, Label: "Agent type that triages them", Kind: "text", Default: "pr-comment-analyzer",
		Help: "The slug of an agent type on the Agents page: its instructions guide the triage, with its model and effort (Sonnet 5.5 at high effort when it sets none). It always runs on Claude Code, read-only."},
	{Key: settingCodeReviewAuto, Label: "Review PRs I am asked to review by itself", Kind: "bool", Default: "off",
		Help: "When someone asks you to review a pull request, iwork starts a review of it, together with the others that look like the same feature, and has it ready when you open it. It never posts anything. Only requests made after you turn this on count."},
	{Key: settingCodeReviewMaster, Label: "Agent type that leads a review", Kind: "text", Default: reviewMasterSlug,
		Help: "The slug of an agent type on the Agents page. It reads the change, writes the overview and is the one you talk to. A review keeps the type it started with."},
	{Key: settingCodeReviewFinder, Label: "Agent type that looks for bugs beside it", Kind: "text", Default: reviewFinderSlug,
		Help: "The slug of an agent type on the Agents page. A small change in one repository is read by the leading agent alone."},
	{Key: settingCodeReviewCap, Label: "Stop a review's agent after", Unit: "dollars", Default: "10", Min: 0, Max: 500, ZeroMeans: "no limit",
		Help: "At API list prices, for each agent turn. It is a brake for a run that goes wrong, not a target: a review usually costs a few dollars."},
	{Key: settingCleanupPRDays, Label: "Offer to archive a task whose PRs are all merged or closed after", Unit: "days", Default: "3", Min: 1, Max: 365,
		Help: "The Clean up page lists such a task once nothing has happened in it for this long, no agent is working or waiting on you, and it has no open question."},
	{Key: settingCleanupDays, Label: "Offer to archive a task with no PR after", Unit: "days", Default: "2", Min: 1, Max: 365,
		Help: "The same for a task that never opened a pull request, often an investigation; its report stays readable once it is archived."},
	{Key: settingReviewIgnore, Label: "Do not triage comments from", Kind: "list", Default: "codecov[bot], dependabot[bot], renovate[bot], vercel[bot], netlify[bot], changeset-bot[bot]",
		Help: "Comma-separated GitHub logins whose comments are status reports rather than review: coverage, deploy previews, dependency bots. github-actions is not listed by default: its API schema-diff comment flags breaking changes."},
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
	case "text":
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

// Setting is a setting as the form shows it.
type Setting struct {
	SettingDef
	Value     string
	IsDefault bool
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
