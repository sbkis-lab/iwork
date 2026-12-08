package main

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A pull request joins a review that exists: from its page, the master then
// reading it, or by the master in a chat.
func TestAPullRequestJoinsAReview(t *testing.T) {
	r := newCrig(t)
	r.script()
	if code, body := r.post("/review", url.Values{"pr": {"acme/api#7"}}); code != 204 {
		t.Fatalf("start: %d %s", code, body)
	}
	r.wait(1, "ready")
	ctx := context.Background()

	if code, _ := r.post("/review/1/add-pr", url.Values{"pr": {"api#7"}}); code < 400 {
		t.Error("one already in it is refused")
	}
	if code, _ := r.post("/review/1/add-pr", url.Values{"pr": {"nonsense"}}); code < 400 {
		t.Error("a name that is no pull request is refused")
	}
	if _, _, err := r.store.CreateCodeReview(ctx, []PRRef{{"acme/web", 9}}, "Other", "me"); err != nil {
		t.Fatal(err)
	}
	if code, body := r.post("/review/1/add-pr", url.Values{"pr": {"web#9"}}); code < 400 || !strings.Contains(body, "is in review 2 already") {
		t.Errorf("one another open review has is refused: %d %s", code, body)
	}
	if _, err := r.store.moveCodeReview(ctx, 2, []string{"queued"}, "closed", ""); err != nil {
		t.Fatal(err)
	}
	if code, body := r.post("/review/1/add-pr", url.Values{"pr": {"https://github.com/acme/web/pull/9"}}); code >= 400 {
		t.Fatalf("add: %d %s", code, body)
	}
	c := r.wait(1, "ready")
	for range 200 {
		if c = r.wait(1, "ready"); len(c.PRs) == 2 && c.PRs[1].HeadOID != "" && strings.Contains(r.read("prompt-update"), "web#9") {
			break
		}
	}
	if len(c.PRs) != 2 || c.PRs[1].Short() != "web#9" || c.PRs[1].Title != "Show refunds" || c.PRs[1].HeadOID == "" {
		t.Fatalf("it is one of the review's: %+v", c.PRs)
	}
	if p := r.read("prompt-update"); !strings.Contains(p, "web#9 (\"Show refunds\", by dana) was added to the review") || !strings.Contains(p, "export const a = 2") {
		t.Errorf("the master reads it, its diff given: %s", p)
	}
	if _, err := os.Stat(filepath.Join(r.s.reviewDir(1), "web", "src", "a.ts")); err != nil {
		t.Errorf("checked out beside the other: %v", err)
	}

	// The master brings one in during a chat, and reads it in the same turn.
	r.s.store.dropReviewPR(ctx, 1, PRRef{"acme/web", 9})
	r.calls("chat", toolCall("add_pr", M{"pr": "web#9"}), toolCall("add_pr", M{"pr": "web#9"}))
	if code, body := r.post("/review/1/ask", url.Values{"text": {"Bring in web#9, the author opened it for F1"}}); code >= 300 && code != 303 {
		t.Fatalf("ask: %d %s", code, body)
	}
	for range 200 {
		if c = r.wait(1, "ready"); strings.Contains(r.read("said-chat"), "already") {
			break
		}
	}
	said := r.read("said-chat")
	if !strings.Contains(said, "web#9 (\\\"Show refunds\\\" by dana) is in this review now") || !strings.Contains(said, "src/a.ts") || !strings.Contains(said, "web#9 is in this review already") {
		t.Errorf("add_pr: %s", said)
	}
	if c, _ = r.store.CodeReview(ctx, 1); len(c.PRs) != 2 || c.PRs[1].ReadHead != c.PRs[1].HeadOID {
		t.Errorf("in, and read by the master: %+v", c.PRs)
	}
}
