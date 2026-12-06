package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

// iwork's own MCP server, for the assistant on Now: the Streamable HTTP
// transport at POST /mcp, one JSON reply per request and no sessions, so
// nothing is held between calls. The assistant's Claude Code gets it through
// --mcp-config with the server's token and the conversation's id, which is
// how a proposal lands in the right conversation. It answers the legacy
// handshake (initialize, up to 2025-11-25) and the per-request protocol of
// 2026-07-28 alike, since it keeps no state either way.

const (
	mcpModern  = "2026-07-28"
	mcpMaxBody = 2 << 20

	mcpThreadHeader = "X-Iwork-Assistant-Thread"
	mcpVersionMeta  = "io.modelcontextprotocol/protocolVersion"
	mcpServerInfo   = "io.modelcontextprotocol/serverInfo"

	rpcParseError     = -32700
	rpcInvalidRequest = -32600
	rpcMethodNotFound = -32601
	rpcInvalidParams  = -32602
	rpcUnsupported    = -32022
)

var (
	mcpLegacy   = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}
	mcpVersions = append([]string{mcpModern}, mcpLegacy...)
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func rpcFail(id json.RawMessage, code int, msg string, data any) *rpcResponse {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return &rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg, Data: data}}
}

func writeRPC(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func unsupportedVersion(requested string) *rpcResponse {
	return rpcFail(nil, rpcUnsupported, "Unsupported protocol version", map[string]any{"supported": mcpVersions, "requested": requested})
}

func (s *Server) mcp(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "the iwork MCP endpoint takes POST only: it has no stream to open and no session to end", http.StatusMethodNotAllowed)
		return
	}
	if v := r.Header.Get("MCP-Protocol-Version"); v != "" && !slices.Contains(mcpVersions, v) {
		writeRPC(w, http.StatusBadRequest, unsupportedVersion(v))
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, mcpMaxBody))
	if err != nil {
		writeRPC(w, http.StatusBadRequest, rpcFail(nil, rpcParseError, "could not read the request", nil))
		return
	}
	body = bytes.TrimSpace(body)
	if bytes.HasPrefix(body, []byte("[")) {
		var batch []json.RawMessage
		if err := json.Unmarshal(body, &batch); err != nil || len(batch) == 0 {
			writeRPC(w, http.StatusBadRequest, rpcFail(nil, rpcParseError, "parse error", nil))
			return
		}
		var out []*rpcResponse
		for _, raw := range batch {
			if resp := s.mcpMessage(r, raw); resp != nil {
				out = append(out, resp)
			}
		}
		if len(out) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		writeRPC(w, http.StatusOK, out)
		return
	}
	var probe struct {
		JSONRPC string `json:"jsonrpc"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		writeRPC(w, http.StatusBadRequest, rpcFail(nil, rpcParseError, "parse error", nil))
		return
	}
	resp := s.mcpMessage(r, body)
	switch {
	case resp == nil:
		w.WriteHeader(http.StatusAccepted)
	case resp.Error != nil && (resp.Error.Code == rpcInvalidRequest || resp.Error.Code == rpcUnsupported):
		writeRPC(w, http.StatusBadRequest, resp)
	default:
		writeRPC(w, http.StatusOK, resp)
	}
}

// mcpMessage answers one JSON-RPC message; nil for a notification or a
// response, which get no reply.
func (s *Server) mcpMessage(r *http.Request, raw json.RawMessage) *rpcResponse {
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil || req.JSONRPC != "2.0" {
		return rpcFail(nil, rpcInvalidRequest, "not a JSON-RPC 2.0 message", nil)
	}
	if req.Method == "" || len(req.ID) == 0 {
		return nil
	}
	version := r.Header.Get("MCP-Protocol-Version")
	var params struct {
		Meta      map[string]json.RawMessage `json:"_meta"`
		Name      string                     `json:"name"`
		Arguments json.RawMessage            `json:"arguments"`
		Protocol  string                     `json:"protocolVersion"`
	}
	if len(req.Params) > 0 {
		_ = json.Unmarshal(req.Params, &params)
	}
	if version == "" {
		_ = json.Unmarshal(params.Meta[mcpVersionMeta], &version)
		if version != "" && !slices.Contains(mcpVersions, version) {
			resp := unsupportedVersion(version)
			resp.ID = req.ID
			return resp
		}
	}
	result := func(v map[string]any) *rpcResponse {
		if version == mcpModern {
			v["resultType"] = "complete"
		}
		return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: v}
	}
	info := map[string]any{"name": "iwork", "version": version}
	tools, instructions := s.mcpToolset(r)
	switch req.Method {
	case "initialize":
		agreed := mcpLegacy[0]
		if slices.Contains(mcpLegacy, params.Protocol) {
			agreed = params.Protocol
		}
		return result(map[string]any{"protocolVersion": agreed, "capabilities": map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo": info, "instructions": instructions})
	case "server/discover":
		return result(map[string]any{"supportedVersions": mcpVersions, "capabilities": map[string]any{"tools": map[string]any{}},
			"_meta": map[string]any{mcpServerInfo: info}, "instructions": instructions})
	case "ping":
		return result(map[string]any{})
	case "tools/list":
		list := make([]map[string]any, 0, len(tools))
		for _, t := range tools {
			list = append(list, map[string]any{"name": t.Name, "description": t.Description, "inputSchema": t.InputSchema})
		}
		return result(map[string]any{"tools": list})
	case "tools/call":
		i := slices.IndexFunc(tools, func(t mcpTool) bool { return t.Name == params.Name })
		if i < 0 {
			return rpcFail(req.ID, rpcInvalidParams, "unknown tool "+params.Name, nil)
		}
		text, err := tools[i].call(s, r, params.Arguments)
		isError := err != nil
		if isError {
			_, text = failText(err, "the task or project you named")
		}
		return result(map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": isError})
	}
	return rpcFail(req.ID, rpcMethodNotFound, "method not found: "+req.Method, nil)
}

const mcpInstructions = "iwork's memory and the way to propose work to the operator: search and context read what iwork knows; propose_task and propose_project put a proposal in the tray above the assistant's box, and nothing starts until the operator presses Start."

type mcpTool struct {
	Name        string
	Description string
	InputSchema map[string]any
	call        func(s *Server, r *http.Request, args json.RawMessage) (string, error)
}

func schemaObject(required []string, props map[string]any) map[string]any {
	schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func schemaString(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func schemaEnum(desc string, values []string) map[string]any {
	return map[string]any{"type": "string", "description": desc, "enum": values}
}

var mcpTools = []mcpTool{
	{
		Name: "propose_task",
		Description: "Propose starting a task: a folder of git worktrees on one branch, with its own coding agent. The proposal appears in the tray above the " +
			"assistant's box with Start, Review and Discard; nothing starts until the operator presses Start. Propose once per thing, then say in one line what you proposed and why.",
		InputSchema: schemaObject([]string{"branch", "repos", "message", "brief", "model", "effort", "why"}, map[string]any{
			"branch": schemaString("The branch, as prefix/slug, for example fix/export-timeout or investigate/login-500."),
			"repos": map[string]any{"type": "array", "minItems": 1, "items": map[string]any{"type": "string"},
				"description": "Repositories the task works in: names as iwork --complete-repos lists them, or @group."},
			"project": schemaString("The project the task belongs to; leave out for a task that stands alone."),
			"from":    schemaString("A task or branch the new branch starts from; leave out for the repositories' default branch."),
			"message": schemaString("The agent's first prompt, ONE line saying what to start on. A longer one is moved into the brief."),
			"brief": schemaString("Markdown: everything the agent needs to know, as it will read it with 'iwork brief': the error, links (Sentry, Datadog, Linear), what you found, " +
				"what to do and what not to do. It is kept in iwork, not in a file."),
			"model":  schemaEnum("The model the task's agent runs on; the operator can change it before Start.", modelIDs()),
			"effort": schemaEnum("The effort level; medium unless the task is sensitive, then high.", taskEfforts),
			"why":    schemaString("One line saying which model rule applied, such as 'known cause, one file' or 'money: invoices', and why the template if you chose one."),
			"template": schemaString("The task template's slug, such as accounting-work when accounting-api is involved; leave out for the default where the task starts. " +
				"Your instructions list the templates."),
		}),
		call: mcpProposeTask,
	},
	{
		Name:        "propose_project",
		Description: "Propose creating a project: the memory of an effort that outlives any one task, with a master agent. It appears in the tray above the assistant's box; nothing is created until the operator presses Start.",
		InputSchema: schemaObject([]string{"name"}, map[string]any{
			"name": schemaString("The project's name: letters, digits, dots, dashes and underscores."),
			"goal": schemaString("One line: what the project is for. Becomes the start of its PROJECT.md."),
		}),
		call: mcpProposeProject,
	},
	{
		Name: "search",
		Description: "Search what iwork remembers: the log (decisions, handoffs), todos and documents of every project, as 'iwork search' does. Every word must appear; the last may be the start of one. " +
			"Case and accents are ignored. Try a second wording before saying nothing was found.",
		InputSchema: schemaObject([]string{"query"}, map[string]any{
			"query":   schemaString("Words to find, not a pattern."),
			"project": schemaString("Search only this project; leave out to search every project."),
			"all":     map[string]any{"type": "boolean", "description": "Search every project, whatever project says."},
		}),
		call: mcpSearch,
	},
	{
		Name: "context",
		Description: "What iwork knows about a task or a project, as 'iwork task show' and 'iwork project show' print it: the brief, decisions, todos, pull requests, sibling tasks and the newest handoff. " +
			"Name a task, or a project.",
		InputSchema: schemaObject(nil, map[string]any{
			"task":    schemaString("A task's name or id."),
			"project": schemaString("A project's name or id."),
		}),
		call: mcpContext,
	},
}

func decodeArgs(raw json.RawMessage, into any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return invalidf("the arguments are not what this tool takes: %v", err)
	}
	return nil
}

// mcpThread is the assistant conversation the call is made in. Proposals
// need one, so a client that is not the assistant on Now proposes nothing.
func (s *Server) mcpThread(ctx context.Context, r *http.Request) (string, error) {
	id := strings.TrimSpace(r.Header.Get(mcpThreadHeader))
	if id == "" {
		return "", invalidf("only the assistant on the panel's Now page proposes work; to start a task yourself, run 'iwork <branch> -r <repos>'")
	}
	if _, err := s.store.Thread(ctx, id); err != nil {
		return "", invalidf("this is not a conversation of the assistant on this server")
	}
	return id, nil
}

func mcpProposeTask(s *Server, r *http.Request, raw json.RawMessage) (string, error) {
	var in struct {
		Branch, Project, From, Message, Brief, Model, Effort, Why, Template string
		Repos                                                               []string
	}
	if err := decodeArgs(raw, &in); err != nil {
		return "", err
	}
	thread, err := s.mcpThread(r.Context(), r)
	if err != nil {
		return "", err
	}
	var repos []string
	for _, repo := range in.Repos {
		repos = append(repos, strings.Fields(repo)...)
	}
	a, err := s.propose(r.Context(), thread, AssistantAction{Kind: "task", Task: &ProposedTask{
		Branch: strings.TrimSpace(in.Branch), Repos: repos, Project: strings.TrimSpace(in.Project), From: strings.TrimSpace(in.From),
		Message: in.Message, Brief: strings.ReplaceAll(in.Brief, "\r\n", "\n"),
		Model: strings.TrimSpace(in.Model), Effort: strings.TrimSpace(in.Effort), Why: in.Why, Template: strings.TrimSpace(in.Template)}})
	if err != nil {
		return "", err
	}
	return a.confirmation(), nil
}

func mcpProposeProject(s *Server, r *http.Request, raw json.RawMessage) (string, error) {
	var in struct{ Name, Goal string }
	if err := decodeArgs(raw, &in); err != nil {
		return "", err
	}
	thread, err := s.mcpThread(r.Context(), r)
	if err != nil {
		return "", err
	}
	a, err := s.propose(r.Context(), thread, AssistantAction{Kind: "project", Project: &ProposedProject{Name: strings.TrimSpace(in.Name), Goal: in.Goal}})
	if err != nil {
		return "", err
	}
	return a.confirmation(), nil
}

func mcpSearch(s *Server, r *http.Request, raw json.RawMessage) (string, error) {
	var in struct {
		Query, Project string
		All            bool
	}
	if err := decodeArgs(raw, &in); err != nil {
		return "", err
	}
	ctx := r.Context()
	var f SearchFilter
	if ref := strings.TrimSpace(in.Project); ref != "" && !in.All {
		p, err := s.store.ResolveProject(ctx, ref)
		if err != nil {
			return "", err
		}
		f.ProjectID = p.ID
	}
	started := time.Now()
	hits, err := s.store.Search(ctx, in.Query, f)
	if err != nil {
		return "", err
	}
	rec := s.searchRecord(r, "cli", strings.TrimSpace(in.Query))
	rec.ResultCount, rec.Top = len(hits), logHits(hits)
	if f.ProjectID != "" {
		rec.Scope, rec.ScopeProjectID = "project", f.ProjectID
	}
	s.logSearch(rec, time.Since(started))
	if len(hits) == 0 {
		return "No matches.", nil
	}
	return hitLines(hits), nil
}

func mcpContext(s *Server, r *http.Request, raw json.RawMessage) (string, error) {
	var in struct{ Task, Project string }
	if err := decodeArgs(raw, &in); err != nil {
		return "", err
	}
	ctx := r.Context()
	in.Task, in.Project = strings.TrimSpace(in.Task), strings.TrimSpace(in.Project)
	switch {
	case in.Task != "":
		t, err := s.store.ResolveTask(ctx, in.Task)
		if err != nil {
			return "", err
		}
		if in.Project != "" {
			p, err := s.store.ResolveProject(ctx, in.Project)
			if err != nil {
				return "", err
			}
			if t.ProjectID != p.ID {
				return "", conflictf("task '%s' does not belong to project '%s'", t.Name, p.Name)
			}
		}
		return s.store.TaskContext(ctx, t.ID, 0)
	case in.Project != "":
		p, err := s.store.ResolveProject(ctx, in.Project)
		if err != nil {
			return "", err
		}
		return s.store.ProjectContext(ctx, p.ID, "", 0)
	}
	return "", invalidf("name a task or a project")
}
