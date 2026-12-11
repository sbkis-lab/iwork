package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// stubReviewer stands in for Claude Code: it finds iwork's address and its key
// in --mcp-config, makes the tool calls the test wrote for this turn, and ends
// with a result line.
const stubReviewer = `#!/bin/sh
cat > "$STUB_DIR/prompt.$$"
case "$(head -c 400 "$STUB_DIR/prompt.$$")" in
  *"You lead this review"*|*"only agent on this review"*) turn=master ;;
  *"judges its foundation"*) turn=$(sed -n 's/.*You are \([a-z0-9-]*\) on this review.*/\1/p' "$STUB_DIR/prompt.$$" | head -1) ;;
  *"other agents are done"*) turn=check ;;
  *"not complete yet"*) turn=gaps ;;
  *"operator writes"*) turn=chat ;;
  *"authors pushed"*|*"pull request joined"*) turn=update ;;
  *"Nobody pushed"*) turn=recheck ;;
  *"have not recorded"*) turn=unrecorded ;;
  *"interrupted"*) turn=resumed ;;
  *) turn=unknown ;;
esac
mv "$STUB_DIR/prompt.$$" "$STUB_DIR/prompt-$turn"
printf '%s\n' "$@" > "$STUB_DIR/args-$turn"
pwd > "$STUB_DIR/pwd-$turn"
if [ -f "$STUB_DIR/fail-$turn" ]; then rm "$STUB_DIR/fail-$turn"; echo '{"type":"result","subtype":"error","is_error":true,"result":"overloaded","total_cost_usd":0.1}'; exit 1; fi
cfg=$(cat "$(grep -A1 '^--mcp-config$' "$STUB_DIR/args-$turn" | tail -1)")
sid=$(grep -A1 -E '^--(session-id|resume)$' "$STUB_DIR/args-$turn" | tail -1)
key=$(printf '%s' "$cfg" | sed 's/.*"X-Iwork-Review":"\([^"]*\)".*/\1/')
url=$(printf '%s' "$cfg" | sed 's/.*"url":"\([^"]*\)".*/\1/')
: > "$STUB_DIR/said-$turn"
if [ -f "$STUB_DIR/calls-$turn" ]; then
  while IFS= read -r call; do
    curl -s -X POST -H 'Content-Type: application/json' -H "X-Iwork-Review: $key" --data-binary "$call" "$url" >> "$STUB_DIR/said-$turn"
  done < "$STUB_DIR/calls-$turn"
fi
echo '{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"/a/b/c.py"}}]}}'
text="done $turn"; [ -f "$STUB_DIR/text-$turn" ] && text=$(cat "$STUB_DIR/text-$turn")
printf '{"type":"result","subtype":"success","result":"%s","session_id":"%s","total_cost_usd":0.25}\n' "$text" "$sid"
`

func toolCall(name string, args any) string {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	return string(b) + "\n"
}

type M = map[string]any

// reviewGH is GitHub: the PRs, its own diff of them, and what is posted.
type reviewGH struct {
	mu     sync.Mutex
	prs    map[string]string
	heads  map[string]string
	during func()
	patch  string
	posted []ghReview
	fail   error
	// failOn limits fail to the posts whose arguments contain it.
	failOn string
	list   string
	talk   string
}

func (g *reviewGH) run(_ context.Context, args ...string) ([]byte, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	line := strings.Join(args, " ")
	switch {
	case args[0] == "pr" && args[1] == "view" && args[len(args)-1] == "headRefOid":
		return []byte(`{"headRefOid":"` + g.heads[args[4]+"#"+args[2]] + `"}`), nil
	case args[0] == "pr" && args[1] == "view":
		if g.prs[args[4]+"#"+args[2]] == "" {
			return nil, &ghError{code: 1, stderr: "HTTP 502"}
		}
		return []byte(g.prs[args[4]+"#"+args[2]]), nil
	case strings.Contains(line, "/compare/"):
		return []byte(g.patch), nil
	case strings.Contains(line, "--method POST"):
		if g.during != nil {
			g.during()
		}
		if g.fail != nil && strings.Contains(line, g.failOn) {
			return nil, g.fail
		}
		b, err := os.ReadFile(args[len(args)-1])
		if err != nil {
			return nil, err
		}
		var rv ghReview
		if err := json.Unmarshal(b, &rv); err != nil {
			return nil, err
		}
		g.posted = append(g.posted, rv)
		return []byte(`{"html_url":"https://github.com/acme/api/pull/7#r1"}`), nil
	case strings.Contains(line, "submittedAt url"):
		return []byte(g.list), nil
	case strings.Contains(line, "reviewThreads"):
		return []byte(g.talk), nil
	}
	return []byte(`{}`), nil
}

type crig struct {
	*answerRig
	t        *testing.T
	gh       *reviewGH
	api, web testRepo
	url      string
	stub     string
}

const oldPy = "import x\n\n\ndef total(items):\n    return sum(items)\n\n\ndef close(lease):\n    lease.end()\n    notify(lease)\n"
const newPy = "import x\n\n\ndef total(items):\n    return sum(items)\n\n\ndef close(lease):\n    lease.end()\n    refund(lease)\n    notify(lease)\n"

func newCrig(t *testing.T) *crig {
	t.Helper()
	r := &crig{answerRig: newAnswerRig(t), t: t, gh: &reviewGH{prs: map[string]string{}, heads: map[string]string{}}, api: newTestRepo(t), web: newTestRepo(t)}
	r.stub = t.TempDir()
	t.Setenv("STUB_DIR", r.stub)
	writeFiles(t, r.stub, map[string]string{"claude": stubReviewer})
	if err := os.Chmod(filepath.Join(r.stub, "claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(r.s)
	t.Cleanup(ts.Close)
	// The stub's turns write through the store, so they end before it closes.
	t.Cleanup(func() { r.s.EndStreams(); r.s.endReviews(10 * time.Second) })
	r.url = ts.URL
	repos := filepath.Join(r.stub, "repos")
	r.s.config.Assistant.Claude, r.s.config.Assistant.ServerURL, r.s.config.Assistant.RepoDir = filepath.Join(r.stub, "claude"), ts.URL, repos
	r.s.config.ReviewDir, r.s.config.ReviewRetry = filepath.Join(r.stub, "reviews"), time.Millisecond
	dirs := map[string]string{"acme/api": r.api.dir, "acme/web": r.web.dir}
	r.s.config.ReviewRemote = func(repo string) string { return dirs[repo] }
	r.store.prSync = newPRSyncer(r.store, PRSyncConfig{On: true, GH: "gh"}, r.gh.run)

	filler := strings.Repeat("x = 1\n", 100)
	r.api.commit(map[string]string{"app/leases.py": oldPy, "app/report.py": "def report(lease):\n    return lease.paid_at\n"})
	r.web.commit(map[string]string{"src/a.ts": "export const a = 1\n"})
	for name, repo := range map[string]testRepo{"api": r.api, "web": r.web} {
		clone := filepath.Join(repos, name)
		testRepo{t, r.stub}.git2("clone", "-q", repo.dir, clone)
		testRepo{t, clone}.git("remote", "set-url", "origin", "git@github.com:acme/"+name+".git")
		repo.git("checkout", "-q", "-b", "feat")
	}
	r.api.commit(map[string]string{"app/leases.py": newPy, "app/big.py": filler, "app/migrations/0002_drop.py": "operations = [\n    migrations.RemoveField(model_name='lease', name='paid_at'),\n]\n"})
	r.api.git("update-ref", "refs/pull/7/head", "HEAD")
	r.web.commit(map[string]string{"src/a.ts": "export const a = 2\n" + strings.Repeat("a()\n", 60)})
	r.web.git("update-ref", "refs/pull/9/head", "HEAD")
	for _, repo := range []testRepo{r.api, r.web} {
		repo.git("checkout", "-q", "main")
		// Work that lands on the base after the PR branched is not the PR's.
		repo.commit(map[string]string{"later.txt": "later\n"})
	}
	r.gh.prs["acme/api#7"] = `{"title":"Refund at lease end","body":"Deposits are refunded when a lease ends.\r\nNothing else changes.","author":{"login":"dana"},"baseRefName":"main","state":"OPEN"}`
	r.gh.prs["acme/web#9"] = `{"title":"Show refunds","body":"","author":{"login":"dana"},"baseRefName":"main","state":"OPEN"}`
	r.gh.patch = `[{"filename":"app/leases.py","patch":"@@ -7,4 +7,5 @@ def total(items):\n \n def close(lease):\n     lease.end()\n+    refund(lease)\n     notify(lease)"}]`
	return r
}

func (r testRepo) git2(args ...string) { r.git(args...) }

func (r *crig) calls(turn string, calls ...string) {
	writeFiles(r.t, r.stub, map[string]string{"calls-" + turn: strings.Join(calls, "")})
}

func (r *crig) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(r.stub, name))
	return string(b)
}

func (r *crig) wait(id int64, state string) CodeReview {
	r.t.Helper()
	for range 600 {
		// Idle first: a review read before its job ended may be from mid-send.
		idle := r.s.reviewDoing(id) == nil
		c, err := r.store.CodeReview(context.Background(), id)
		if err != nil {
			r.t.Fatal(err)
		}
		if c.State == state && idle {
			return c
		}
		if c.State == "failed" && state != "failed" {
			r.t.Fatalf("the review stopped: %s", c.Note)
		}
		time.Sleep(50 * time.Millisecond)
	}
	r.t.Fatal("the review did not get to " + state)
	return CodeReview{}
}

// atHead tells GitHub each PR is where the review read it.
func (r *crig) atHead(c CodeReview) {
	r.gh.mu.Lock()
	defer r.gh.mu.Unlock()
	for _, p := range c.PRs {
		r.gh.heads[p.Ref().String()] = p.HeadOID
	}
}

func (r *crig) post(path string, form url.Values) (int, string) {
	r.t.Helper()
	req, _ := http.NewRequest("POST", r.url+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Iwork-Fetch", "1")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func (r *crig) page(path string) string {
	r.t.Helper()
	res, err := http.Get(r.url + path)
	if err != nil {
		r.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		r.t.Fatalf("%s: %d %s", path, res.StatusCode, b)
	}
	return string(b)
}

func finding(title, area, path string, start, end int, key string, line int) M {
	return M{"title": title, "area": area, "severity": "blocking", "why": "It calls `refund`, see F1.", "if_merged": "Money leaves.", "comment": "Is this meant?",
		"evidence":   []M{{"kind": "code", "code": M{"pr": "api#7", "path": path, "start_line": start, "end_line": end, "key_text": key}}},
		"comment_on": M{"pr": "api#7", "path": "app/leases.py", "line": line}}
}

func (r *crig) script() {
	answer := M{"label": "Yes", "tone": "good", "text": "It is."}
	// The line numbers are wrong but the text is there once: it is moved.
	r.calls("finder", toolCall("add_finding", finding("Refunds on its own", "behaviour", "app/leases.py", 1, 3, "refund(lease)", 10)))
	r.calls("master",
		toolCall("add_finding", finding("Not in the file", "foundation", "app/leases.py", 1, 3, "never_there()", 10)),
		toolCall("add_finding", finding("Not in the diff", "foundation", "app/leases.py", 8, 11, "refund(lease)", 1)),
		toolCall("set_overview", M{"title": "Refunds", "summary": "Refunds deposits.", "new_or_changed": answer, "foundation": answer, "behind_a_flag": answer, "does_what_it_says": answer,
			"claims": []M{{"text": "Deposits are refunded on Sundays", "pr": "api#7", "holds": "yes", "actual": "x"}}}),
		toolCall("set_overview", M{"title": "Refunds", "summary": "Refunds deposits.", "new_or_changed": answer, "foundation": answer, "behind_a_flag": answer, "does_what_it_says": answer,
			"claims": []M{{"text": "Deposits are refunded when a lease ends. Nothing else changes.", "pr": "api#7", "holds": "yes", "actual": "It does."}}}))
	r.calls("check", toolCall("add_finding", finding("Still reads the column", "foundation", "app/report.py", 1, 2, "lease.paid_at", 10)))
	r.calls("gaps", toolCall("set_overview", M{"tables": []M{{"name": "Lease", "pr": "api", "status": "changed", "columns": []M{{"name": "paid_at", "type": "date", "change": "removed", "existing_rows": "Lost.", "found_in": "The report."}}}},
		"stories": []M{{"actor": "Tenant", "title": "Get the deposit back", "status": "changed", "before": "Staff refund it by hand.", "after": "It is refunded when the lease ends.", "said": "yes", "tables": []string{"Lease"},
			"path": []M{{"from": "Tenant", "to": "web: Lease page", "action": "ends the lease", "status": "same"}, {"from": "web: Lease page", "to": "api: POST /leases/end", "action": "POST with lease_id", "status": "changed"},
				{"from": "api: POST /leases/end", "to": "api: POST /leases/end", "action": "refund(lease)", "status": "new", "findings": []string{"F1"}}}}}}))
	writeFiles(r.t, r.stub, map[string]string{"text-gaps": "Look at F2 first."})
}

func TestAReviewSaysWhatItRanOn(t *testing.T) {
	r := newCrig(t)
	ctx := context.Background()
	id, _, err := r.store.CreateCodeReview(ctx, []PRRef{{"acme/api", 7}}, "Refunds", "operator")
	if err != nil {
		t.Fatal(err)
	}
	r.s.config.CodexDir = t.TempDir()
	writeFiles(t, r.s.config.CodexDir, map[string]string{"2026/12/07/rollout-2026-12-07T10-00-00-th1.jsonl": `{"timestamp":"2026-12-07T10:00:00.000Z","type":"turn_context","payload":{"model":"gpt-6-codex","effort":"xhigh"}}` + "\n"})
	for _, run := range []ReviewRun{
		{Role: "master", Step: "read", Agent: "claude", Model: "claude-opus-5-5", Effort: "high", Session: "a", Cost: 2},
		{Role: "finder", Step: "read", Agent: "codex", Session: "th1"},
		{Role: "master", Step: "chat", Agent: "claude", Model: "claude-opus-5-5", Effort: "high", Session: "a", Cost: 1},
	} {
		started, err := r.store.startReviewRun(ctx, id, run)
		if err != nil {
			t.Fatal(err)
		}
		if run.Role == "finder" {
			if c, _ := r.store.CodeReview(ctx, id); c.Reviewers()[1].Now() != "Codex · its default model" {
				t.Errorf("before Codex has said: %+v", c.Reviewers())
			}
		}
		started.State, started.Session, started.Cost = "done", run.Session, run.Cost
		r.s.learnModel(&started)
		if err := r.store.endReviewRun(ctx, id, started); err != nil {
			t.Fatal(err)
		}
	}
	// Another model in the settings is for new reviews.
	master, _ := r.store.AgentType(ctx, reviewMasterSlug)
	master.Model = "claude-sonnet-5-5"
	if _, err := r.store.SaveAgentType(ctx, master, false, "operator"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/review/1", "/review"} {
		page := r.page(path)
		if !strings.Contains(page, "Claude · Opus 5.5 · high") || !strings.Contains(page, "Codex · gpt-6-codex · xhigh") || strings.Contains(page, "Sonnet 5.5 · high") || !strings.Contains(page, "$3.00") {
			t.Errorf("%s says what it ran on", path)
		}
	}
}

func TestCodeReviewFromStartToGitHub(t *testing.T) {
	r := newCrig(t)
	r.script()
	ctx := context.Background()
	if code, body := r.post("/review", url.Values{"pr": {"acme/api#7 acme/web#9"}}); code != 204 {
		t.Fatalf("start: %d %s", code, body)
	}
	c := r.wait(1, "ready")
	said := r.read("said-master")
	for _, want := range []string{"do not hold", "is not in the diff; a comment can go on lines 7-11", "is not in api#7's title or description"} {
		if !strings.Contains(said, want) {
			t.Errorf("the tools did not refuse with %q:\n%s", want, said)
		}
	}
	if len(c.Findings) != 2 || c.Findings[0].Title != "Still reads the column" || c.Findings[0].Ref() != "F1" || c.Findings[1].Ref() != "F2" {
		t.Fatalf("findings are numbered in the order shown: %+v", c.Findings)
	}
	if got := c.Findings[1].Evidence[0].Code; got.Start > 10 || got.End < 10 || got.Key[0] != 10 {
		t.Errorf("the pointer was not moved to its text: %+v", got)
	}
	if !strings.Contains(c.Findings[0].Why, "see F2") {
		t.Errorf("mentions follow the new numbers: %s", c.Findings[0].Why)
	}
	notes, _ := r.store.ReviewNotes(ctx, 1)
	if len(notes) != 1 || notes[0].Text != "Look at F1 first." {
		t.Errorf("the opening: %+v", notes)
	}
	if p := r.read("prompt-master"); !strings.Contains(p, "remove lease.paid_at") || !strings.Contains(p, "+   10     refund(lease)") || strings.Contains(p, "later.txt") {
		t.Errorf("the master's prompt:\n%.3000s", p)
	}
	if !strings.Contains(r.read("args-check"), "--resume") || strings.Contains(r.read("args-master"), "--resume") {
		t.Error("the check goes on in the master's own session")
	}
	if len(c.Overview.Tables) != 1 || c.Cost() != 0.5 {
		t.Errorf("the overview was completed: %+v, $%.2f", c.Overview.Tables, c.Cost())
	}
	if out := (testRepo{t, filepath.Join(r.stub, "repos", "api")}).git("status", "--short", "--branch"); out != "## main...origin/main" {
		t.Errorf("the operator's clone was touched: %s", out)
	}

	html := r.page("/review/1")
	for _, want := range []string{"What changes, for whom", "Get the deposit back", "api: POST /leases/end", "3. refund(lease)", "data-table=\"Lease\"", "Still reads the column", "data-line=\"10\"", "paid_at", "not changed", "Deposits are refunded when a lease ends"} {
		if !strings.Contains(html, want) {
			t.Errorf("the page does not show %q", want)
		}
	}
	if f := r.page("/review/1/file?pr=api%237&path=app/leases.py"); !strings.Contains(f, "refund") {
		t.Errorf("a file's diff: %s", f)
	}

	f := c.Findings[1]
	must := func(path string, form url.Values) {
		t.Helper()
		if code, body := r.post(path, form); code >= 300 {
			t.Fatalf("%s: %d %s", path, code, body)
		}
	}
	if code, body := r.post("/review/1/submit", nil); code != 409 || !strings.Contains(body, "choose a verdict") {
		t.Errorf("nothing is sent without a verdict: %d %s", code, body)
	}
	must(fmt.Sprintf("/review/1/finding/%d/pick", f.ID), url.Values{"pick": {"1"}})
	must("/review/1/verdict", url.Values{"pr": {"acme/api#7"}, "verdict": {"changes"}})
	must("/review/1/verdict", url.Values{"pr": {"acme/web#9"}, "verdict": {"approve"}})
	if code, _ := r.post("/review/1/comment", url.Values{"pr": {"api#7"}, "path": {"app/leases.py"}, "line": {"1"}, "text": {"x"}}); code != 409 {
		t.Error("a comment off the diff is refused")
	}
	// GitHub's own diff has no line 2 of the migration, so this goes in the body.
	must("/review/1/comment", url.Values{"pr": {"api#7"}, "path": {"app/migrations/0002_drop.py"}, "line": {"2"}, "text": {"Copy the dates first."}})
	if args := r.read("args-master"); !strings.Contains(args, "--restricted") || strings.Contains(args, "X-Iwork-Review") {
		t.Errorf("the agent is confined, and its key is not on its command line:\n%s", args)
	}
	edits := make(chan int, 1)
	r.gh.during = func() {
		r.gh.during = nil
		if page := r.page("/review/1"); !strings.Contains(page, ">Submitting…</button>") || !strings.Contains(page, "sending: request changes") {
			t.Error("the page says it is being sent")
		}
		go func() {
			code, _ := r.post(fmt.Sprintf("/review/1/finding/%d/comment", f.ID), url.Values{"text": {"Too late."}})
			edits <- code
		}()
		edits <- <-edits
	}
	code, body := r.post("/review/1/submit", url.Values{fmt.Sprintf("c%d", f.ID): {"My own words."}, "sacme/api#7": {"Two things."}})
	if code != 409 || !strings.Contains(body, "api#7 sent back") || !strings.Contains(body, "new commits you have not reviewed") || len(r.gh.posted) != 1 {
		t.Errorf("a PR that moved is not approved: %d %s", code, body)
	}
	if code := <-edits; code != 409 {
		t.Errorf("a comment on its way to GitHub was edited: %d", code)
	}
	r.atHead(c)
	must("/review/1/submit", nil)
	if len(r.gh.posted) != 2 {
		t.Fatalf("one review per PR: %+v", r.gh.posted)
	}
	api, web := r.gh.posted[0], r.gh.posted[1]
	if api.Event != "REQUEST_CHANGES" || len(api.Comments) != 1 || api.Comments[0] != (ghReviewComment{"app/leases.py", 10, "RIGHT", "My own words."}) || api.CommitID != c.PRs[0].HeadOID ||
		!strings.HasPrefix(api.Body, "Two things.\n\n[`app/migrations/0002_drop.py:2`](https://github.com/acme/api/blob/") || !strings.HasSuffix(api.Body, "Copy the dates first.") {
		t.Errorf("api's review: %+v", api)
	}
	if web.Event != "APPROVE" || web.Body != "" || len(web.Comments) != 0 {
		t.Errorf("web's review: %+v", web)
	}
	if c = r.wait(1, "submitted"); c.Findings[0].PostedAt != "" || c.Findings[1].PostedAt == "" {
		t.Errorf("only what was ticked is marked sent: %+v", c.Findings)
	}
	if code, _ := r.post("/review/1/submit", nil); code != 409 || len(r.gh.posted) != 2 {
		t.Error("a second press sends nothing")
	}
	if code, body := r.post("/review/1/comment", url.Values{"pr": {"api#7"}, "text": {"Late."}}); code != 409 {
		t.Errorf("a comment after it was sent goes nowhere, so it is refused: %d %s", code, body)
	}
}

func TestSubmitSendsTheDecidedPRsAndKeepsTheRest(t *testing.T) {
	r := newCrig(t)
	r.script()
	r.post("/review", url.Values{"pr": {"acme/api#7,acme/web#9"}})
	r.atHead(r.wait(1, "ready"))
	r.post("/review/1/verdict", url.Values{"pr": {"acme/web#9"}, "verdict": {"approve"}})
	if code, body := r.post("/review/1/submit", nil); code >= 300 {
		t.Fatalf("one decided PR is sent: %d %s", code, body)
	}
	c := r.wait(1, "ready")
	if len(r.gh.posted) != 1 || c.PRs[1].PostState != "posted" || c.PRs[0].PostState != "" {
		t.Errorf("only web#9 went: %d posted, %+v", len(r.gh.posted), c.PRs)
	}
	if code, body := r.post("/review/1/submit", nil); code != 409 || !strings.Contains(body, "choose a verdict for api#7") {
		t.Errorf("the next submit asks for the one left: %d %s", code, body)
	}
}

func TestCodeReviewFollowsAPushAndAnswers(t *testing.T) {
	r := newCrig(t)
	r.script()
	// The API was overloaded once: the read goes on in the same session.
	writeFiles(t, r.stub, map[string]string{"fail-master": "", "calls-resumed": r.read("calls-master")})
	r.post("/review", url.Values{"pr": {"acme/api#7,acme/web#9"}})
	c := r.wait(1, "ready")
	if !strings.Contains(r.read("args-resumed"), "--resume") {
		t.Error("a read that failed is resumed")
	}
	if code, _ := r.post("/review", url.Values{"pr": {"acme/web#9 acme/api#7"}}); code != 204 {
		t.Error("the same PRs open the review there is")
	}
	if code, body := r.post("/review", url.Values{"pr": {"acme/web#9"}}); code != 204 {
		t.Errorf("one of its PRs opens it too: %d %s", code, body)
	}
	if cs, _ := r.store.CodeReviews(context.Background(), ""); len(cs) != 1 {
		t.Errorf("a PR is in one open review at a time: %d reviews", len(cs))
	}

	r.calls("chat", toolCall("submit_review", M{"prs": []M{{"pr": "web#9", "verdict": "approve"}}}), toolCall("pick_findings", M{"refs": []string{"F2"}, "pick": true}))
	r.post("/review/1/ask", url.Values{"text": {"Is F2 real? If so tick it."}})
	c = r.wait(1, "ready")
	for range 100 {
		if notes, _ := r.store.ReviewNotes(context.Background(), 1); len(notes) == 3 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	c = r.wait(1, "ready")
	if len(r.gh.posted) != 0 || !strings.Contains(r.read("said-chat"), "does not clearly say to send") {
		t.Errorf("an agent approved on its own: %s", r.read("said-chat"))
	}
	if !c.Findings[1].Picked() {
		t.Error("the master ticks what it is asked to")
	}

	r.api.git("checkout", "-q", "feat")
	r.api.commit(map[string]string{"app/leases.py": "# one more line\n" + newPy, "app/report.py": "def report(lease):\n    return None\n"})
	r.api.git("update-ref", "refs/pull/7/head", "HEAD")
	web := r.gh.prs["acme/web#9"]
	r.gh.mu.Lock()
	r.gh.prs["acme/web#9"] = ""
	r.gh.mu.Unlock()
	r.post("/review/1/update", nil)
	for range 100 {
		if c = r.wait(1, "ready"); c.Note != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(c.Note, "did not finish") || c.PRs[0].HeadOID != c.PRs[0].ReadHead || c.Findings[1].Line != 10 {
		t.Fatalf("half an update moved the review: %q %+v", c.Note, c.PRs[0])
	}
	r.gh.mu.Lock()
	r.gh.prs["acme/web#9"] = web
	r.gh.mu.Unlock()
	if code, body := r.post("/review/1/update", nil); code >= 300 {
		t.Fatalf("update: %d %s", code, body)
	}
	for range 100 {
		if r.read("prompt-update") != "" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	c = r.wait(1, "ready")
	if f := c.Findings[1]; f.Line != 11 || f.Evidence[0].Code.Key[0] != 11 || f.Stale != "" || !f.Picked() {
		t.Errorf("a finding follows its line: %+v", f)
	}
	f := c.Findings[0]
	if !strings.Contains(f.Stale, "app/report.py") || !f.Evidence[0].Gone || !strings.Contains(r.page("/review/1"), "A push since then changed this code.") {
		t.Errorf("a finding whose code is gone says so: %+v", f)
	}
	r.post(fmt.Sprintf("/review/1/finding/%d/pick", f.ID), url.Values{"pick": {"1"}})
	if c, _ = r.store.CodeReview(context.Background(), 1); c.Findings[0].Stale != "" {
		t.Error("ticking it again says it still holds")
	}
	if code, _ := r.post("/review/1/comment", url.Values{"pr": {"api#7"}, "head": {"0123abc"}, "path": {"app/leases.py"}, "line": {"11"}, "text": {"x"}}); code != 409 {
		t.Error("a comment written on older code is refused")
	}
	if p := r.read("prompt-update"); !strings.Contains(p, "# one more line") || strings.Contains(p, "src/a.ts") {
		t.Errorf("the update shows only what changed:\n%.2000s", p)
	}
	if code, _ := r.post("/review/1/close", nil); code >= 300 {
		t.Error("close")
	}
	for range 100 {
		if !isDir(r.s.reviewDir(1)) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Error("a closed review keeps no worktrees")
}

func TestUnansweredPostIsNotSentTwice(t *testing.T) {
	r := newCrig(t)
	r.script()
	r.post("/review", url.Values{"pr": {"acme/api#7 acme/web#9"}})
	c := r.wait(1, "ready")
	r.atHead(c)
	r.post("/review/1/verdict", url.Values{"pr": {"acme/api#7"}, "verdict": {"skip"}})
	r.post("/review/1/verdict", url.Values{"pr": {"acme/web#9"}, "verdict": {"approve"}})
	r.gh.fail = &ghError{code: 1, stderr: "gh: Validation Failed (HTTP 422)"}
	if code, body := r.post("/review/1/submit", nil); code != 409 || !strings.Contains(body, "GitHub refused it") {
		t.Errorf("a refusal: %d %s", code, body)
	}
	r.gh.fail = &ghError{code: 1, stderr: "net/http: timeout awaiting response headers"}
	if _, body := r.post("/review/1/submit", nil); !strings.Contains(body, "may have arrived") {
		t.Errorf("no answer: %s", body)
	}
	r.gh.fail = nil
	r.gh.list = `{"data":{"viewer":{"login":"me"},"repository":{"pullRequest":{"reviews":{"nodes":[{"submittedAt":"2001-01-01T00:00:00Z","url":"https://github.com/old","author":{"login":"me"},"commit":{"oid":"` + c.PRs[1].HeadOID + `"}},
		{"submittedAt":"2999-01-01T00:00:00Z","url":"https://github.com/x","author":{"login":"Me"},"commit":{"oid":"` + c.PRs[1].HeadOID + `"}}]}}}}}`
	if code, body := r.post("/review/1/submit", nil); code >= 300 || len(r.gh.posted) != 0 {
		t.Errorf("it had arrived, so it is not sent again: %d %s %+v", code, body, r.gh.posted)
	}
	if c = r.wait(1, "submitted"); c.PRs[1].PostURL != "https://github.com/x" {
		t.Errorf("%+v", c.PRs[1])
	}
}

func TestOwnPRGoesToItsAgent(t *testing.T) {
	if got := verdictsFor(true); strings.Join(got, " ") != "agent comment skip" {
		t.Errorf("GitHub refuses an author's own approval: %v", got)
	}
	doc := ownReviewDoc(ReviewPR{Repo: "acme/api", Number: 7, Title: "T", HeadOID: "abcdef1234"}, []Finding{{Num: 2, Source: "finder", Title: "Wrong", Comment: "Fix it.", Path: "a.py", Line: 3}})
	for _, want := range []string{"# Review of api#7", "## F2 Wrong", "`a.py:3", "Fix it."} {
		if !strings.Contains(doc, want) {
			t.Errorf("no %q in\n%s", want, doc)
		}
	}
}

func TestOnlyTheOperatorsWordsSubmit(t *testing.T) {
	c := CodeReview{PRs: []ReviewPR{{Repo: "acme/api", Number: 7}, {Repo: "acme/web", Number: 9}}}
	for _, x := range []struct {
		asked, verdict, chosen string
		api, web               bool
	}{
		{"Approve all", "approve", "", true, true}, {"looks good, ship it", "approve", "", true, true}, {"Submit it", "changes", "changes", true, true}, {"post the comments please", "comment", "", true, true},
		{"request changes on api", "changes", "", true, false}, {"Thanks. Approve web#9.", "approve", "", false, true}, {"hand these to the agent", "agent", "", true, true},
		{"Submit it", "approve", "", false, false}, {"Submit it", "changes", "", false, false}, {"Is this safe?", "approve", "", false, false}, {"don't approve yet", "approve", "", false, false},
		{"Should I post this as a comment or a question?", "comment", "", false, false}, {"What happens if we approve it", "approve", "", false, false}, {"Do not submit anything", "comment", "comment", false, false}, {"", "comment", "comment", false, false},
	} {
		if api, web := maySubmit(x.asked, c, c.PRs[0], x.verdict, x.chosen), maySubmit(x.asked, c, c.PRs[1], x.verdict, x.chosen); api != x.api || web != x.web {
			t.Errorf("%q as %s: api %v, web %v", x.asked, x.verdict, api, web)
		}
	}
}

func TestSameLineNeedsItsNeighbours(t *testing.T) {
	a := strings.Split("func a() {\n\tone()\n}\n\nfunc b() {\n\ttwo()\n}\n\nfunc c() {\n\tthree()\n}", "\n")
	moved := append([]string{"// new", ""}, a...)
	for n := range a {
		if got := sameLine(a, moved, n+1); got != n+3 {
			t.Errorf("line %d %q is at %d, not %d", n+1, a[n], got, n+3)
		}
	}
	if got := sameLine(a, append(strings.Split("func x() {\n\tfour()\n}\n", "\n"), a[8:]...), 7); got != 0 {
		t.Errorf("a brace of code that is gone was found at %d", got)
	}
	twice := append(append([]string{}, a...), a...)
	if got := sameLine(a[4:7], twice, 2); got != 0 {
		t.Errorf("a line in two places was pinned to %d", got)
	}
}

func TestFindingNumbersStaySmallAndCodeIsNotRewritten(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	if _, _, err := s.CreateCodeReview(ctx, []PRRef{{"acme/api", 7}}, "T", "operator"); err != nil {
		t.Fatal(err)
	}
	add := func(area string) Finding {
		t.Helper()
		f, err := s.PutFinding(ctx, Finding{ReviewID: 1, Source: "master", Area: area, Severity: "blocking", Title: area, Why: "Like F1 and F2.", Comment: "c", Repo: "acme/api", Number: 7}, false)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	bug, gone, _ := add("bug"), add("intent"), add("foundation")
	if err := s.settleFinding(ctx, 1, gone.ID, "withdrawn"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetOverview(ctx, 1, ReviewOverview{Summary: "See F1.", Claims: []Claim{{Actual: "F3", Findings: []string{"F1", "F2"}, Code: &CodeRef{Path: "src/F1.tsx", KeyText: "F1"}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.renumberFindings(ctx, 1); err != nil {
		t.Fatal(err)
	}
	c, _ := s.CodeReview(ctx, 1)
	cl := c.Overview.Claims[0]
	if c.Findings[0].Title != "foundation" || c.Findings[0].Ref() != "F1" || c.Findings[0].Why != "Like F2 and a dropped finding." || c.Overview.Summary != "See F2." || cl.Actual != "F1" ||
		strings.Join(cl.Findings, " ") != "F2" || cl.Code.Path != "src/F1.tsx" || cl.Code.KeyText != "F1" {
		t.Errorf("%+v\n%+v", c.Findings, cl)
	}
	if f := add("bug"); f.Ref() != "F3" {
		t.Errorf("the next finding is %s", f.Ref())
	}
	// An agent's new words are not what the operator ticked.
	_ = s.settleFinding(ctx, 1, bug.ID, "picked")
	bug.Comment = "other"
	for asked, want := range map[bool]string{true: "picked", false: "open"} {
		_ = s.settleFinding(ctx, 1, bug.ID, "picked")
		bug.Comment += "."
		if _, err := s.PutFinding(ctx, bug, asked); err != nil {
			t.Fatal(err)
		}
		c, _ = s.CodeReview(ctx, 1)
		if f, _ := c.finding("F2"); f.State != want {
			t.Errorf("asked %v: %s", asked, f.State)
		}
	}
}

func TestReviewTogether(t *testing.T) {
	pr := func(repo, author, branch, title string) PullRequest {
		return PullRequest{Repo: "acme/" + repo, Number: len(repo), Author: author, HeadRef: branch, BaseRef: "main", Title: title}
	}
	got := reviewTogether([]PullRequest{pr("api", "dana", "feat/x", "One"), pr("web", "dana", "feat/y", "Two (ABC-12)"), pr("ledger", "Dana", "feat/x", "Three"), pr("admin", "omar", "feat/x", "Four"),
		pr("mobile", "dana", "abc-12-thing", "Five"), pr("api", "dana", "z", "Six")})
	var out []string
	for _, g := range got {
		var names []string
		for _, p := range g {
			names = append(names, repoName(p.Repo))
		}
		out = append(out, strings.Join(names, "+"))
	}
	if strings.Join(out, " ") != "api+ledger web+mobile" {
		t.Errorf("%v", out)
	}
}

func TestReviewTextIsEscaped(t *testing.T) {
	got := string(reviewText("Use `<b>` <script> as in F2"))
	if got != `Use <code>&lt;b&gt;</code> &lt;script&gt; as in <a class="cr-ref" href="#F2" data-go="F2">F2</a>` {
		t.Error(got)
	}
	if md := string(reviewMD("See F2 and `F3`.")); !strings.Contains(md, `data-go="F2"`) || strings.Contains(md, `data-go="F3"`) {
		t.Error(md)
	}
}

func TestAReviewDrawsItsOverviewWithTheColumnsReadFromTheCode(t *testing.T) {
	r := newCrig(t)
	r.script()
	r.api.git("checkout", "-q", "feat")
	r.api.commit(map[string]string{"app/models.py": "class Refund(Base):\n    amount = models.DecimalField(max_digits=14, decimal_places=4)\n    reason = models.TextField(null=True)\n"})
	r.api.git("update-ref", "refs/pull/7/head", "HEAD")
	r.api.git("checkout", "-q", "main")
	r.must("/review", url.Values{"pr": {"acme/api#7"}})
	r.wait(1, "ready")
	o := ReviewOverview{
		Tables: []TableChange{
			{Name: "Refund", PR: "api#7", Status: "new", Columns: []TableColumn{{Name: "amount", Change: "added"}}},
			{Name: "Lease", PR: "api#7", Status: "changed", Columns: []TableColumn{{Name: "paid_at", Change: "removed", Existing: "dropped with the column"}}},
		},
		Flow:      []FlowStep{{PR: "api#7", Title: "Lease ends", Status: "existing"}, {PR: "api#7", Title: "Deposit refunded", Status: "new", Gate: "none"}},
		Behaviour: []BehaviourChange{{After: "A refund is recorded.", Said: "yes"}},
		Claims:    []Claim{{Text: "Nothing else changes", PR: "api#7", Holds: "some", Actual: "The report reads paid_at."}},
	}
	if err := r.store.SetOverview(context.Background(), 1, o); err != nil {
		t.Fatal(err)
	}
	page := r.page("/review/1")
	svg, _, _ := strings.Cut(page[strings.Index(page, `<svg class="cr-er"`)+1:], "</svg>")
	for _, want := range []string{">Refund</text>", "amount", "decimal(14,4)", "reason", ">Lease</text>", "paid_at"} {
		if !strings.Contains(svg, want) {
			t.Errorf("the diagram lacks %q, read from the code:\n%s", want, svg)
		}
	}
	for _, want := range []string{"Changes to an existing table: Lease", "dropped with the column", "Found in",
		`<ol class="cr-flow">`, "Deposit refunded", "no flag",
		"The PR says", "Nothing else changes", "in some cases", "The report reads paid_at.",
		`<td class="muted"></td><td>A refund is recorded.`} {
		if !strings.Contains(page, want) {
			t.Errorf("the review page lacks %q", want)
		}
	}
}

func TestReviewerTokensClaude(t *testing.T) {
	var out reviewerOut
	line := `{"type":"result","subtype":"success","result":"ok","session_id":"s","total_cost_usd":1.5,"usage":{"input_tokens":999},"modelUsage":{"claude-opus-5":{"inputTokens":10,"outputTokens":20,"cacheReadInputTokens":300,"cacheCreationInputTokens":4000,"costUSD":1.2},"claude-haiku-5-5":{"inputTokens":1,"outputTokens":2,"cacheReadInputTokens":3,"cacheCreationInputTokens":4,"costUSD":0.3}}}`
	readClaudeEvent([]byte(line), &out, func(string) {})
	if want := (Tokens{Input: 11, Cached: 303, CacheWrite: 4004, Output: 22}); out.tokens != want {
		t.Fatalf("tokens = %+v, want %+v", out.tokens, want)
	}
	if out.cost != 1.5 {
		t.Fatalf("cost = %v", out.cost)
	}
}

func TestReviewerTokensCodex(t *testing.T) {
	var out reviewerOut
	line := `{"type":"turn.completed","usage":{"input_tokens":56675,"cached_input_tokens":28288,"cache_write_input_tokens":5,"output_tokens":900,"reasoning_output_tokens":400}}`
	readCodexEvent([]byte(line), &out, func(string) {})
	want := Tokens{Input: 28387, Cached: 28288, CacheWrite: 5, Output: 900}
	if out.tokens != want {
		t.Fatalf("tokens = %+v, want %+v", out.tokens, want)
	}
	if got := out.tokens.minus(Tokens{Input: 30000, Cached: 1000}); got != (Tokens{0, 27288, 5, 900}) {
		t.Fatalf("minus = %+v", got)
	}
}

func TestParseCodexPrices(t *testing.T) {
	d, _ := settingDef(settingCodeReviewCodexPrices)
	got := parseCodexPrices(d.Default + "\nbroken line\ngpt-x 1 2")
	if len(got) != 2 || got["gpt-6.2-sol"] != (codexPrice{2, 0.1, 10}) || got["gpt-6-luna"] != (codexPrice{0.1, 0.01, 0.5}) {
		t.Fatalf("prices = %+v", got)
	}
	if _, err := d.normalize(d.Default); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"gpt-x 1 2", "gpt-x 1 2 -3", "gpt-x a b c", "gpt-x 1 2 3 4"} {
		if _, err := d.normalize(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestCodexCost(t *testing.T) {
	prices := parseCodexPrices("gpt-6.2-sol 2.00 0.10 10.00")
	tk := Tokens{Input: 1_000_000, Cached: 2_000_000, CacheWrite: 500_000, Output: 100_000}
	// 1M*2 + 2M*0.10 + 0.5M*2 + 0.1M*10 = 2 + 0.2 + 1 + 1
	if got := codexCost(prices, "gpt-6.2-sol", tk); math.Abs(got-4.2) > 1e-9 {
		t.Fatalf("cost = %v, want 4.2", got)
	}
	if got := codexCost(prices, "gpt-unknown", tk); got != 0 {
		t.Fatalf("unknown model cost = %v, want 0", got)
	}
}

func TestTokenCount(t *testing.T) {
	for _, c := range []struct {
		n    int64
		want string
	}{{0, "0"}, {850, "850"}, {12000, "12k"}, {12345, "12.3k"}, {999949, "999.9k"}, {999950, "1M"}, {1200000, "1.2M"}, {1250000, "1.3M"}} {
		if got := tokenCount(c.n); got != c.want {
			t.Errorf("tokenCount(%d) = %q, want %q", c.n, got, c.want)
		}
	}
}

func TestTokensBreakdown(t *testing.T) {
	for _, c := range []struct {
		name string
		in   Tokens
		want string
	}{
		{"zero", Tokens{}, ""},
		{"mix", Tokens{Input: 12345, Cached: 1200000, Output: 8000}, "12,345 input · 1,200,000 cached · 8,000 output"},
		{"all", Tokens{12345, 1200000, 3000, 8000}, "12,345 input · 1,200,000 cached · 3,000 cache writes · 8,000 output"},
	} {
		if got := c.in.Breakdown(); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
