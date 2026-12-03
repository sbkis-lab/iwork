package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

type mcpRig struct {
	t      *testing.T
	s      *Store
	c      client
	thread string
}

func newMCPRig(t *testing.T, token string) mcpRig {
	t.Helper()
	s, c := newTestServer(t, ServeConfig{Token: token})
	th, err := s.CreateThread(context.Background(), "a conversation")
	if err != nil {
		t.Fatal(err)
	}
	return mcpRig{t: t, s: s, c: c, thread: th.ID}
}

// post sends one JSON-RPC body to /mcp as the assistant's Claude Code does.
func (r mcpRig) post(body string, hdr map[string]string) (int, http.Header, string) {
	r.t.Helper()
	req, _ := http.NewRequest("POST", r.c.base+"/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if r.c.token != "" {
		req.Header.Set("Authorization", "Bearer "+r.c.token)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, res.Header, string(b)
}

func (r mcpRig) rpc(method, params string, hdr map[string]string) map[string]any {
	r.t.Helper()
	if params == "" {
		params = "{}"
	}
	code, h, body := r.post(`{"jsonrpc":"2.0","id":7,"method":"`+method+`","params":`+params+`}`, hdr)
	if code != 200 || !strings.HasPrefix(h.Get("Content-Type"), "application/json") {
		r.t.Fatalf("%s: %d %s %s", method, code, h.Get("Content-Type"), body)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil || out["jsonrpc"] != "2.0" || out["id"] != float64(7) {
		r.t.Fatalf("%s: not a JSON-RPC reply to 7: %s", method, body)
	}
	return out
}

// call runs a tool as the assistant's conversation and returns its text and
// whether the tool reported an error.
func (r mcpRig) call(tool string, args map[string]any, hdr map[string]string) (string, bool) {
	r.t.Helper()
	if hdr == nil {
		hdr = map[string]string{mcpThreadHeader: r.thread}
	}
	params, _ := json.Marshal(map[string]any{"name": tool, "arguments": args})
	res := r.rpc("tools/call", string(params), hdr)
	result, _ := res["result"].(map[string]any)
	if result == nil {
		r.t.Fatalf("%s: no result: %v", tool, res)
	}
	content := result["content"].([]any)[0].(map[string]any)
	if content["type"] != "text" {
		r.t.Fatalf("%s: content %v", tool, content)
	}
	isErr, _ := result["isError"].(bool)
	return content["text"].(string), isErr
}

func TestMCPHandshakeAndTransport(t *testing.T) {
	r := newMCPRig(t, "")

	res := r.rpc("initialize", `{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"claude-code","version":"2"}}`, nil)["result"].(map[string]any)
	info := res["serverInfo"].(map[string]any)
	if res["protocolVersion"] != "2025-06-18" || info["name"] != "iwork" || res["capabilities"].(map[string]any)["tools"] == nil {
		t.Errorf("initialize: %v", res)
	}
	if res := r.rpc("initialize", `{"protocolVersion":"1999-01-01"}`, nil)["result"].(map[string]any); res["protocolVersion"] != "2025-11-25" {
		t.Errorf("an unknown version is answered with the newest this server speaks: %v", res["protocolVersion"])
	}
	if _, ok := res["resultType"]; ok {
		t.Error("a legacy result carries no resultType")
	}

	if code, _, body := r.post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil); code != 202 || body != "" {
		t.Errorf("a notification is accepted with no body: %d %q", code, body)
	}
	if code, _, body := r.post(`{"jsonrpc":"2.0","id":3,"result":{}}`, nil); code != 202 || body != "" {
		t.Errorf("so is a response: %d %q", code, body)
	}
	if res := r.rpc("ping", "", nil)["result"].(map[string]any); len(res) != 0 {
		t.Errorf("ping: %v", res)
	}
	if e := r.rpc("resources/list", "", nil)["error"].(map[string]any); e["code"] != float64(rpcMethodNotFound) {
		t.Errorf("an unknown method: %v", e)
	}

	// The per-request protocol of 2026-07-28 needs no handshake.
	meta := `{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}`
	d := r.rpc("server/discover", meta, nil)["result"].(map[string]any)
	if d["resultType"] != "complete" || !strings.Contains(toJSON(d["supportedVersions"]), "2026-07-28") || !strings.Contains(toJSON(d["supportedVersions"]), "2025-11-25") {
		t.Errorf("server/discover: %v", d)
	}
	if res := r.rpc("tools/list", meta, map[string]string{"MCP-Protocol-Version": "2026-07-28"})["result"].(map[string]any); res["resultType"] != "complete" || len(res["tools"].([]any)) != 4 {
		t.Errorf("a modern tools/list: %v", res)
	}
	code, _, body := r.post(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, map[string]string{"MCP-Protocol-Version": "1900-01-01"})
	if code != 400 || !strings.Contains(body, "-32022") || !strings.Contains(body, "2026-07-28") {
		t.Errorf("an unsupported version is refused with the versions that are: %d %s", code, body)
	}

	code, h, _ := r.post(`{"jsonrpc":"2.0","id":1,"method":"ping"}`, nil)
	req, _ := http.NewRequest("GET", r.c.base+"/mcp", nil)
	got, err := http.DefaultClient.Do(req)
	if err != nil || got.StatusCode != 405 || got.Header.Get("Allow") != "POST" {
		t.Errorf("no stream to open: %v %v", got, err)
	}
	if code != 200 || h.Get("Mcp-Session-Id") != "" {
		t.Errorf("no sessions: %d %v", code, h)
	}
	if code, _, body := r.post("{not json", nil); code != 400 || !strings.Contains(body, "-32700") {
		t.Errorf("a parse error: %d %s", code, body)
	}
	if code, _, body := r.post(`{"id":1,"method":"ping"}`, nil); code != 400 || !strings.Contains(body, "-32600") {
		t.Errorf("not JSON-RPC 2.0: %d %s", code, body)
	}
	code, _, body = r.post(`[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","method":"notifications/initialized"},{"jsonrpc":"2.0","id":2,"method":"ping"}]`, nil)
	var batch []map[string]any
	if json.Unmarshal([]byte(body), &batch); code != 200 || len(batch) != 2 {
		t.Errorf("a batch is answered request by request: %d %s", code, body)
	}
}

func toJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestMCPToolsAreDescribed(t *testing.T) {
	r := newMCPRig(t, "")
	tools := r.rpc("tools/list", "", nil)["result"].(map[string]any)["tools"].([]any)
	want := map[string][]string{
		"propose_task":    {"branch", "repos", "message", "brief", "model", "effort", "why"},
		"propose_project": {"name"},
		"search":          {"query"},
		"context":         nil,
	}
	if len(tools) != len(want) {
		t.Fatalf("%d tools", len(tools))
	}
	for _, x := range tools {
		tool := x.(map[string]any)
		name := tool["name"].(string)
		schema := tool["inputSchema"].(map[string]any)
		if _, ok := want[name]; !ok || len(tool["description"].(string)) < 40 || schema["type"] != "object" || schema["properties"] == nil {
			t.Errorf("%s: %v", name, tool)
			continue
		}
		var required []string
		req, _ := schema["required"].([]any)
		for _, f := range req {
			required = append(required, f.(string))
		}
		if strings.Join(required, ",") != strings.Join(want[name], ",") {
			t.Errorf("%s requires %v, want %v", name, required, want[name])
		}
		for prop, def := range schema["properties"].(map[string]any) {
			if def.(map[string]any)["description"] == nil {
				t.Errorf("%s.%s has no description", name, prop)
			}
		}
	}
}

func TestMCPProposesInTheConversationItIsCalledFrom(t *testing.T) {
	r := newMCPRig(t, "")
	ctx := context.Background()
	text, isErr := r.call("propose_task", map[string]any{
		"branch": "investigate/boom", "repos": []string{"api", "@stack"}, "project": "", "message": "Look into the boom",
		"brief": "# Boom\r\n\r\nSentry ABC-1\r\n", "model": "claude-opus-5-5", "effort": "high", "why": "open design"}, nil)
	if isErr || !strings.Contains(text, "Proposed task investigate/boom in api @stack (#") || !strings.Contains(text, "tray above the box") {
		t.Fatalf("propose_task: %v %q", isErr, text)
	}
	actions, _ := r.s.Actions(ctx, r.thread)
	if len(actions) != 1 || actions[0].State != "pending" {
		t.Fatalf("one pending proposal in the conversation: %+v", actions)
	}
	task := actions[0].Task
	if task.Branch != "investigate/boom" || strings.Join(task.Repos, " ") != "api @stack" || task.Message != "Look into the boom" ||
		task.Brief != "# Boom\n\nSentry ABC-1\n" || task.Model != "claude-opus-5-5" || task.Effort != "high" || task.Why != "open design" {
		t.Errorf("the proposal: %+v", task)
	}

	if text, isErr = r.call("propose_project", map[string]any{"name": "billing", "goal": "Move billing to the new ledger"}, nil); isErr || !strings.Contains(text, "Proposed project billing") {
		t.Fatalf("propose_project: %v %q", isErr, text)
	}
	if actions, _ = r.s.Actions(ctx, r.thread); len(actions) != 2 || actions[1].Project.Goal != "Move billing to the new ledger" {
		t.Errorf("the project proposal: %+v", actions)
	}

	for name, tc := range map[string]struct {
		tool string
		args map[string]any
		want string
	}{
		"a bad branch":     {"propose_task", map[string]any{"branch": "bad branch", "repos": []string{"api"}}, "invalid branch name"},
		"no repos":         {"propose_task", map[string]any{"branch": "fix/x"}, "name at least one repo"},
		"an unknown model": {"propose_task", map[string]any{"branch": "fix/x", "repos": []string{"api"}, "model": "gpt-9"}, "unknown model"},
		"a bad project":    {"propose_project", map[string]any{"name": "no/slash"}, "invalid project name"},
		"wrong types":      {"propose_task", map[string]any{"branch": 7}, "arguments"},
	} {
		if text, isErr := r.call(tc.tool, tc.args, nil); !isErr || !strings.Contains(text, tc.want) {
			t.Errorf("%s: error=%v %q", name, isErr, text)
		}
	}
	if _, err := r.s.CreateProject(ctx, "exists", ""); err != nil {
		t.Fatal(err)
	}
	if text, isErr := r.call("propose_project", map[string]any{"name": "exists"}, nil); !isErr || !strings.Contains(text, "already exists") {
		t.Errorf("a project that exists: %v %q", isErr, text)
	}
	if actions, _ = r.s.Actions(ctx, r.thread); len(actions) != 2 {
		t.Errorf("refused proposals are not stored: %d", len(actions))
	}
}

func TestMCPProposalsNeedAKnownThread(t *testing.T) {
	r := newMCPRig(t, "")
	for name, hdr := range map[string]map[string]string{
		"no thread":      {},
		"unknown thread": {mcpThreadHeader: "00000000-0000-4000-8000-000000000000"},
	} {
		for _, tool := range []string{"propose_task", "propose_project"} {
			text, isErr := r.call(tool, map[string]any{"branch": "fix/x", "repos": []string{"api"}, "name": "p"}, hdr)
			if !isErr || !strings.Contains(text, "assistant") {
				t.Errorf("%s, %s: error=%v %q", name, tool, isErr, text)
			}
		}
	}
	if actions, _ := r.s.PendingActions(context.Background()); len(actions) != 0 {
		t.Errorf("nothing was proposed: %+v", actions)
	}
	// Reading needs no conversation.
	if _, isErr := r.call("search", map[string]any{"query": "anything"}, map[string]string{}); isErr {
		t.Error("search works without a thread")
	}
	if e := r.rpc("tools/call", `{"name":"drop_tables","arguments":{}}`, nil)["error"].(map[string]any); e["code"] != float64(rpcInvalidParams) {
		t.Errorf("an unknown tool: %v", e)
	}
}

func TestMCPSearchAndContextReturnWhatTheCLIPrints(t *testing.T) {
	r := newMCPRig(t, "")
	ctx := context.Background()
	p, _ := r.s.CreateProject(ctx, "billing", "")
	other, _ := r.s.CreateProject(ctx, "inbox", "")
	task, err := r.s.CreateTask(ctx, NewTask{Name: "feat-export", ProjectID: p.ID, Branch: "feat/export"})
	if err != nil {
		t.Fatal(err)
	}
	sc := Scope{ProjectID: p.ID, TaskID: task.ID}
	if _, err := r.s.AppendLog(ctx, sc, "decision", "the export streams rows, never buffers them"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.AppendLog(ctx, Scope{ProjectID: other.ID}, "decision", "the export runs nightly"); err != nil {
		t.Fatal(err)
	}

	_, cli := r.c.do("GET", "/api/search?q=export&all=1", nil, nil)
	if text, isErr := r.call("search", map[string]any{"query": "export", "all": true}, nil); isErr || text != cli || !strings.Contains(text, "billing") || !strings.Contains(text, "inbox") {
		t.Errorf("search --all: %v\n%q\nwant %q", isErr, text, cli)
	}
	_, cli = r.c.do("GET", "/api/search?q=export&project=billing", nil, nil)
	if text, _ := r.call("search", map[string]any{"query": "export", "project": "billing"}, nil); text != cli || strings.Contains(text, "inbox") {
		t.Errorf("search -p billing:\n%q\nwant %q", text, cli)
	}
	if text, isErr := r.call("search", map[string]any{"query": "nothingmatchesthis"}, nil); isErr || text != "No matches." {
		t.Errorf("no match: %v %q", isErr, text)
	}
	if text, isErr := r.call("search", map[string]any{"query": "x", "project": "nope"}, nil); !isErr || !strings.Contains(text, "not found") {
		t.Errorf("an unknown project: %v %q", isErr, text)
	}
	if _, isErr := r.call("search", map[string]any{"query": "  "}, nil); !isErr {
		t.Error("nothing to search for")
	}
	var logged int
	if err := r.s.db.QueryRow(`SELECT count(*) FROM search_log WHERE actor = 'assistant' AND source = 'assistant' AND query = 'export'`).Scan(&logged); err != nil || logged != 2 {
		t.Errorf("searches through MCP are logged as the assistant's: %d, %v", logged, err)
	}

	_, cli = r.c.do("GET", "/api/context?task="+url.QueryEscape(task.Name), nil, nil)
	if text, isErr := r.call("context", map[string]any{"task": "feat-export"}, nil); isErr || text != cli || !strings.Contains(text, "streams rows") {
		t.Errorf("task context: %v\n%q\nwant %q", isErr, text, cli)
	}
	_, cli = r.c.do("GET", "/api/context?project=billing", nil, nil)
	if text, isErr := r.call("context", map[string]any{"project": "billing"}, nil); isErr || text != cli || !strings.Contains(text, "feat-export") {
		t.Errorf("project context: %v\n%q\nwant %q", isErr, text, cli)
	}
	for name, args := range map[string]map[string]any{
		"neither":            {},
		"an unknown task":    {"task": "feat-nope"},
		"an unknown project": {"project": "nope"},
		"a task of another":  {"task": "feat-export", "project": "inbox"},
	} {
		if text, isErr := r.call("context", args, nil); !isErr || text == "" {
			t.Errorf("%s: %v %q", name, isErr, text)
		}
	}
}

func TestMCPFollowsTheAPIsAuth(t *testing.T) {
	r := newMCPRig(t, "s3cret")
	ping := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	for name, hdr := range map[string]map[string]string{
		"no token":    {"Authorization": ""},
		"wrong token": {"Authorization": "Bearer nope"},
	} {
		req, _ := http.NewRequest("POST", r.c.base+"/mcp", strings.NewReader(ping))
		req.Header.Set("Authorization", hdr["Authorization"])
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 401 || strings.Contains(string(body), "<html") {
			t.Errorf("%s: %d %s", name, res.StatusCode, body)
		}
	}
	if code, _, body := r.post(ping, nil); code != 200 {
		t.Errorf("the token: %d %s", code, body)
	}
	if code, _, body := r.post(ping, map[string]string{"Origin": "https://evil.example"}); code != 403 {
		t.Errorf("another website cannot drive it from a browser: %d %s", code, body)
	}
	// Proposals still need the conversation on top of the token.
	if text, isErr := r.call("propose_project", map[string]any{"name": "x"}, map[string]string{}); !isErr || !strings.Contains(text, "assistant") {
		t.Errorf("a token alone proposes nothing: %v %q", isErr, text)
	}
}
