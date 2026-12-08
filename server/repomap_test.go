package main

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// mapRig is a review rig whose machine also has a clone of acme/ops.
func mapRig(t *testing.T) (*crig, testRepo) {
	t.Helper()
	r := newCrig(t)
	ops := newTestRepo(t)
	ops.commit(map[string]string{"run.sh": "echo one\n"})
	clone := filepath.Join(r.stub, "repos", "ops")
	testRepo{t, r.stub}.git("clone", "-q", ops.dir, clone)
	testRepo{t, clone}.git("remote", "set-url", "origin", "git@github.com:acme/ops.git")
	dirs := r.s.config.ReviewRemote
	r.s.config.ReviewRemote = func(repo string) string {
		if repo == "acme/ops" {
			return ops.dir
		}
		return dirs(repo)
	}
	r.store.repoDir = filepath.Join(r.stub, "repos")
	r.s.config.LookDir = filepath.Join(r.stub, "look")
	return r, ops
}

func TestTheRepositoryMap(t *testing.T) {
	r, _ := mapRig(t)
	ctx := context.Background()
	n, unsure, err := r.store.keepDraft(ctx, []string{"api", "web", "ops"}, "Here it is:\n"+`{"repos":[{"name":"api","about":"The API.","uses":[{"repo":"gone","for":"x"},{"repo":"api","for":"itself"}]},
		{"name":"Web","about":"The web app.","uses":[{"repo":"API","for":"leases"}]},{"name":"other","about":"not here"}],"unsure":["Who runs ops?"]}`)
	if err != nil || n != 2 || len(unsure) != 1 {
		t.Fatalf("the draft: %d %v %v", n, unsure, err)
	}
	if _, _, err := r.store.keepDraft(ctx, nil, "I could not."); err == nil {
		t.Error("an answer that is no map is refused")
	}
	if code, body := r.c.do("POST", "/api/repos/api", url.Values{"uses": {"ops: deploys"}}, nil); code != 200 || !strings.Contains(body, "uses ops (deploys)") || !strings.Contains(body, "used by web (leases)") {
		t.Fatalf("a correction: %d %s", code, body)
	}
	if code, _ := r.c.do("POST", "/api/repos/api", url.Values{"uses": {"nowhere: x"}}, nil); code == 200 {
		t.Error("a use of a repository that is not there is refused")
	}
	if code, _ := r.c.do("POST", "/repos/map/api", url.Values{"about": {"mine"}}, map[string]string{"X-Iwork-Session": "s"}); code != 403 {
		t.Errorf("the panel's form is the operator's: %d", code)
	}
	if code, body := r.c.do("POST", "/repos/map/web", url.Values{"about": {"The staff app."}, "uses": {"api: leases and refunds\nops"}}, map[string]string{"X-Iwork-Fetch": "1"}); code != 204 && code != 303 {
		t.Fatalf("saving: %d %s", code, body)
	}
	// What the operator wrote outlives the next draft.
	if n, _, err := r.store.keepDraft(ctx, []string{"api", "web", "ops"}, `{"repos":[{"name":"web","about":"Wrong."},{"name":"ops","about":"Scripts."}]}`); err != nil || n != 1 {
		t.Fatalf("drafted again: %d %v", n, err)
	}
	// So does it after an agent has corrected a part of it.
	if code, body := r.c.do("POST", "/api/repos/web", url.Values{"uses": {"ops: scripts"}}, map[string]string{"X-Iwork-Session": "s"}); code != 200 {
		t.Fatalf("an agent's correction: %d %s", code, body)
	}
	if n, _, err := r.store.keepDraft(ctx, []string{"api", "web", "ops"}, `{"repos":[{"name":"web","about":"Wrong."}]}`); err != nil || n != 0 {
		t.Errorf("a draft after it: %d %v", n, err)
	}
	if code, body := r.c.do("POST", "/api/repos/web", url.Values{"drop": {"ops"}}, nil); code != 200 || strings.Contains(body, "ops") {
		t.Errorf("a use taken away: %d %s", code, body)
	}
	if err := r.store.EditRepo(ctx, "web", nil, []RepoUse{{Uses: "ops"}}, nil, "operator"); err != nil {
		t.Fatal(err)
	}
	_, text := r.c.do("GET", "/api/repos", nil, nil)
	if want := "api: The API.\n  used by web (leases and refunds)\nops: Scripts.\n  used by api (deploys); web\nweb: The staff app.\n"; text != want {
		t.Errorf("the map:\n%s\nwant:\n%s", text, want)
	}
	if page := r.page("/repos"); !strings.Contains(page, "leases and refunds") || !strings.Contains(page, "by an agent") {
		t.Error("the page shows it")
	}
	p, _ := r.store.CreateProject(ctx, "billing", "")
	task, err := r.store.CreateTask(ctx, NewTask{Name: "feat-x", ProjectID: p.ID, Branch: "feat/x", Repos: []TaskRepo{{Repo: "api", Branch: "feat/x"}}})
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := r.store.TaskContext(ctx, task.ID, 0); !strings.Contains(c, "  api: The API.\n    used by web (leases and refunds)\n    uses ops (deploys)\n  others: ops, web\n") || strings.Contains(c, "The staff app") {
		t.Errorf("a task is told what is around its own:\n%s", c)
	}
	if c, _ := r.store.ProjectContext(ctx, p.ID, "", 0); !strings.Contains(c, "web: The staff app.") {
		t.Errorf("a master is told all of it:\n%s", c)
	}
}

func TestLookGivesTheNewestMain(t *testing.T) {
	r, ops := mapRig(t)
	look := func() lookedAt {
		t.Helper()
		l, err := r.s.lookRepo(context.Background(), "OPS")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	again := func() { r.s.looked = nil }
	read := func(l lookedAt) string {
		b, _ := os.ReadFile(filepath.Join(l.Path, "run.sh"))
		return string(b)
	}
	clone := testRepo{t, filepath.Join(r.stub, "repos", "ops")}
	state := func() string {
		return clone.git("status", "--porcelain", "--branch") + clone.git("for-each-ref", "refs/heads", "refs/remotes", "refs/tags") + clone.git("config", "--local", "--list")
	}
	before := state()
	ops.commit(map[string]string{"run.sh": "echo two\n"})
	l := look()
	if read(l) != "echo two\n" || l.Note != "" {
		t.Fatalf("newer than the clone: %q %+v", read(l), l)
	}
	writeFiles(t, l.Path, map[string]string{"run.sh": "mine\n", "stray.txt": "x\n"})
	ops.commit(map[string]string{"run.sh": "echo three\n"})
	again()
	if l = look(); read(l) != "echo three\n" {
		t.Errorf("after a push: %q", read(l))
	}
	if _, err := os.Stat(filepath.Join(l.Path, "stray.txt")); err == nil {
		t.Error("what was written there is thrown away")
	}
	if now := state(); now != before {
		t.Errorf("the operator's clone is as it was:\n%s\nnow:\n%s", before, now)
	}

	// A checkout cut short, and a clone made anew, are both repaired.
	if err := os.Remove(filepath.Join(l.Path, ".git")); err != nil {
		t.Fatal(err)
	}
	if l = look(); read(l) != "echo three\n" {
		t.Errorf("a broken copy: %q", read(l))
	}
	if err := os.RemoveAll(clone.dir); err != nil {
		t.Fatal(err)
	}
	testRepo{t, r.stub}.git("clone", "-q", ops.dir, clone.dir)
	clone.git("remote", "set-url", "origin", "git@github.com:acme/ops.git")
	again()
	if l = look(); read(l) != "echo three\n" {
		t.Errorf("after the clone was made anew: %q", read(l))
	}

	// Nothing outside the copies is ever checked out or cleaned.
	writeFiles(t, clone.dir, map[string]string{"work.txt": "mine\n"})
	if err := os.RemoveAll(l.Path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(clone.dir, l.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.lookRepo(context.Background(), "ops"); err == nil {
		t.Error("a link in a copy's place is refused")
	}
	for _, at := range []string{clone.dir, r.s.config.LookDir, filepath.Join(r.s.config.LookDir, "..", "repos", "ops"), filepath.Join(l.Path, "sub")} {
		if err := r.s.checkoutAt(context.Background(), clone.dir, at, l.OID); err == nil {
			t.Errorf("%s is not iwork's to check out in", at)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(clone.dir, "work.txt")); string(b) != "mine\n" {
		t.Error("the operator's work is untouched")
	}
	if err := os.Remove(l.Path); err != nil {
		t.Fatal(err)
	}
	r.s.config.ReviewRemote = func(string) string { return filepath.Join(r.stub, "nowhere") }
	again()
	if l = look(); l.OID == "" || !strings.Contains(l.Note, "could not fetch it") {
		t.Errorf("without the remote it says so: %+v", l)
	}
	if _, err := r.s.lookRepo(context.Background(), "../ops/.."); err == nil {
		t.Error("only a clone's name is looked up")
	}
	if code, body := r.c.do("POST", "/api/look", url.Values{"repo": {"ops"}}, nil); code != 200 || !strings.HasPrefix(body, l.Path+"\n") {
		t.Errorf("the CLI reads the path off the first line: %d %s", code, body)
	}
}

func TestAReviewReadsTheRepositoriesAroundIt(t *testing.T) {
	r, _ := mapRig(t)
	// The clock moves while the review's jobs read it.
	var later atomic.Int64
	now := r.store.now
	r.store.now = func() time.Time { return now().Add(time.Duration(later.Load())) }
	ctx := context.Background()
	if err := r.store.SetRepo(ctx, "web", "The web app.", []RepoUse{{Uses: "api", What: "leases"}}, "operator"); err != nil {
		t.Fatal(err)
	}
	answer := M{"label": "Yes", "tone": "good", "text": "It is."}
	inWeb := M{"pr": "web", "path": "web/src/a.ts", "start_line": 1, "end_line": 1, "key_text": "export const a = 1"}
	f := finding("The web app breaks", "contract", "app/leases.py", 8, 11, "refund(lease)", 10)
	f["evidence"] = append(f["evidence"].([]M), M{"kind": "code", "code": inWeb})
	r.calls("master", toolCall("add_finding", f),
		toolCall("set_overview", M{"title": "Refunds", "summary": "Refunds deposits.", "new_or_changed": answer, "foundation": answer, "behind_a_flag": answer, "does_what_it_says": answer,
			"claims":  []M{{"text": "Deposits are refunded when a lease ends.", "pr": "api#7", "holds": "yes", "actual": "It does."}},
			"tables":  []M{{"name": "Lease", "pr": "api", "status": "changed", "columns": []M{{"name": "paid_at", "type": "date", "change": "removed", "existing_rows": "Lost.", "found_in": "The report."}}}},
			"stories": []M{{"actor": "Tenant", "title": "Get the deposit back", "status": "new", "after": "It is refunded.", "said": "yes", "path": []M{{"from": "Tenant", "to": "api: leases", "action": "ends the lease", "status": "new"}}}}}))
	r.calls("gaps", toolCall("set_overview", M{"other_repos": []M{{"repo": "web", "effect": "breaks", "text": "It reads it."}}}),
		toolCall("set_overview", M{"other_repos": []M{{"repo": "web", "effect": "breaks", "text": "It reads it.", "findings": []string{"F1"}, "code": inWeb}}}))
	if code, body := r.post("/review", url.Values{"pr": {"acme/api#7"}}); code != 204 {
		t.Fatalf("start: %d %s", code, body)
	}
	c := r.wait(1, "ready")
	if len(c.Repos) != 1 || c.Repos[0] != (ReviewRepo{Name: "web", Repo: "acme/web", OID: c.Repos[0].OID}) {
		t.Fatalf("the repository that uses it is opened: %+v", c.Repos)
	}
	prompt := r.read("prompt-master")
	if !strings.Contains(prompt, "  web/: The web app.\n    uses api (leases)\n") || !strings.Contains(prompt, "open_repo brings any other repository into your working directory, when the change or a question reaches into it: ops.") {
		t.Errorf("the agent is told what is there:\n%s", prompt[max(0, len(prompt)-900):])
	}
	if !strings.Contains(r.read("prompt-gaps"), "other_repos says nothing about web, which uses api") {
		t.Errorf("its users have to be answered for: %s", r.read("prompt-gaps"))
	}
	if said := r.read("said-gaps"); !strings.Contains(said, "web breaks, so give the finding that shows it") {
		t.Errorf("a break has to be shown: %s", said)
	}
	page := r.page("/review/1")
	if !strings.Contains(page, "Other repositories") || strings.Count(page, "src/a.ts") < 2 || strings.Contains(page, "not in the review") {
		t.Error("the page shows the other repository's code")
	}

	// A question that reaches further: the master opens what it needs.
	r.gh.talk = `{"data":{"repository":{"pullRequest":{"title":"Ops deploys refunds","state":"OPEN","author":{"login":"dana"}}}}}`
	r.calls("chat", toolCall("pr_discussion", M{"pr": "ops#3"}), toolCall("open_repo", M{"repo": "ops"}), toolCall("open_repo", M{"repo": "api"}), toolCall("open_repo", M{"repo": "nope"}))
	if code, body := r.post("/review/1/ask", url.Values{"text": {"Does ops use it?"}}); code >= 300 && code != 303 {
		t.Fatalf("ask: %d %s", code, body)
	}
	for range 200 {
		if c = r.wait(1, "ready"); len(c.Repos) == 2 && strings.Contains(r.read("said-chat"), "nope") {
			break
		}
	}
	said := r.read("said-chat")
	if !strings.Contains(said, "Ops deploys refunds") || !strings.Contains(said, "ops is in your working directory as ops/") || !strings.Contains(said, "api is already here: api#7") || !strings.Contains(said, "there is no repository") {
		t.Errorf("open_repo: %s", said)
	}
	if _, err := os.Stat(filepath.Join(r.s.reviewDir(1), "ops", "run.sh")); err != nil {
		t.Error("it is in the review's folder")
	}

	// A change that depends on another pull request: the master reads its code.
	inPR := M{"pr": "web#9", "path": "src/a.ts", "start_line": 1, "end_line": 1, "key_text": "export const a = 2"}
	dep := finding("Needs web#9", "contract", "app/leases.py", 8, 11, "refund(lease)", 10)
	dep["evidence"] = []M{{"kind": "code", "code": inPR}}
	r.calls("chat", toolCall("open_repo", M{"repo": "web", "pr": 9}), toolCall("open_repo", M{"repo": "web#9"}),
		toolCall("read_diff", M{"pr": "web#9", "path": "src/a.ts"}), toolCall("read_diff", M{"pr": "web", "path": "src/a.ts"}),
		toolCall("add_finding", dep), toolCall("open_repo", M{"repo": "web", "pr": 99}))
	if code, body := r.post("/review/1/ask", url.Values{"text": {"Does it need web#9?"}}); code >= 300 && code != 303 {
		t.Fatalf("ask: %d %s", code, body)
	}
	for range 200 {
		if c = r.wait(1, "ready"); len(c.Repos) == 3 && strings.Contains(r.read("said-chat"), "web#99") {
			break
		}
	}
	said = r.read("said-chat")
	for _, want := range []string{"Show refunds", "by dana, open) is in your working directory as web-9/", "src/a.ts +61 -1", "web#9 is in your working directory as web-9/",
		"a()", "web is at its main branch", "GitHub did not return web#99"} {
		if !strings.Contains(said, want) {
			t.Errorf("open_repo with a pull request: no %q in %s", want, said)
		}
	}
	var opened ReviewRepo
	for _, o := range c.Repos {
		if o.PR == 9 {
			opened = o
		}
	}
	if opened.Name != "web" || opened.Base == "" || opened.Base == opened.OID {
		t.Errorf("web#9 is kept with where it left its base: %+v", c.Repos)
	}
	if b, err := os.ReadFile(filepath.Join(r.s.reviewDir(1), "web-9", "src", "a.ts")); err != nil || !strings.HasPrefix(string(b), "export const a = 2") {
		t.Errorf("its code is checked out beside the main branch: %q %v", b, err)
	}
	if b, _ := os.ReadFile(filepath.Join(r.s.reviewDir(1), "web", "src", "a.ts")); !strings.HasPrefix(string(b), "export const a = 1") {
		t.Errorf("web's main stays: %q", b)
	}
	if p := r.s.aroundPrompt(ctx, c); !strings.Contains(p, "web-9/ is web#9") || strings.Contains(p, "  web-9/") {
		t.Errorf("later turns are told it is there:\n%s", p)
	}
	page = r.page("/review/1")
	if !strings.Contains(page, "web#9 · src/a.ts") || strings.Contains(page, `data-pr="web#9"`) {
		t.Error("the page shows the other pull request's code, which takes no comments")
	}

	// Tidied away, a question brings them back where they were.
	waitTidy := func() {
		t.Helper()
		r.s.tidyReviews(ctx)
		for i := 0; r.s.reviewDoing(1) != nil && i < 200; i++ {
			time.Sleep(20 * time.Millisecond)
		}
	}
	later.Store(int64(reviewTidyAfter + time.Hour))
	waitTidy()
	later.Store(0)
	if isDir(r.s.reviewDir(1)) {
		t.Error("the folder is gone with its last worktree")
	}
	if err := r.s.reviewWorktrees(ctx, c); err != nil || !isDir(filepath.Join(r.s.reviewDir(1), "web")) {
		t.Errorf("checked out again: %v", err)
	}
	// An update keeps pointers into a repository that did not move.
	findings, o, err := r.s.followReview(ctx, c, c)
	if err != nil || findings[0].Evidence[1].Gone || o.Others[0].Code == nil {
		t.Errorf("followed: %+v %+v %v", findings, o.Others, err)
	}
	pushed := c
	pushed.PRs = slices.Clone(c.PRs)
	pushed.PRs[0].HeadOID = pushed.PRs[0].BaseOID
	if findings, o, err = r.s.followReview(ctx, c, pushed); err != nil || !findings[0].Evidence[0].Gone || findings[0].Evidence[1].Gone || o.Others[0].Code == nil {
		t.Errorf("followed after a push: %+v %+v %v", findings, o.Others, err)
	}

	// A clone that is gone costs the review that repository, not its answers.
	if err := os.Rename(filepath.Join(r.stub, "repos", "ops"), filepath.Join(r.stub, "repos", "ops-tools")); err != nil {
		t.Fatal(err)
	}
	if err := r.s.reviewWorktrees(ctx, c); err != nil {
		t.Errorf("the review goes on without it: %v", err)
	}
	for range 2 {
		if p, _, err := r.s.openReviewRepo(ctx, 1, "ops-tools", 0); err != nil || p.Short() != "ops-tools" || p.Repo != "acme/ops" {
			t.Errorf("a folder with another name than on GitHub: %+v %v", p, err)
		}
	}

	// Long after it ended, git may forget the commits.
	if _, err := r.store.moveCodeReview(ctx, 1, []string{"ready"}, "closed", ""); err != nil {
		t.Fatal(err)
	}
	later.Store(int64(reviewForgetAfter + reviewTidyAfter + time.Hour))
	waitTidy()
	waitTidy()
	if out := (testRepo{t, filepath.Join(r.stub, "repos", "web")}).git("for-each-ref", "refs/iwork/review"); strings.TrimSpace(out) != "" {
		t.Errorf("refs left behind: %s", out)
	}
}
