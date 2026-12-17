package publicmcp

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/middleware"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestProgramIssueMCPToolsScopesDiscoveryInvocationAndRedaction(t *testing.T) {
	const (
		progID    = "33333333-3333-4333-8333-333333333333"
		issueID   = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		runID     = "66666666-6666-4666-8666-666666666666"
		commentID = "88888888-8888-4888-8888-888888888888"
		secretOut = "SUPER_SECRET_STDOUT_VALUE_DO_NOT_LOG"
	)

	var calls []recordedCall
	var logged []db.InsertMCPCallLogParams

	base := newProgramMCPBackend(t, &calls)
	r := chi.NewRouter()

	writeJSON := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	record := func(req *http.Request) map[string]any {
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		calls = append(calls, recordedCall{
			Method:      req.Method,
			Path:        req.URL.Path,
			Query:       req.URL.RawQuery,
			ActorSource: req.Header.Get("X-Actor-Source"),
			UserID:      req.Header.Get("X-User-ID"),
			WorkspaceID: req.Header.Get("X-Workspace-ID"),
			IdemKey:     req.Header.Get("Idempotency-Key"),
			Body:        body,
		})
		return body
	}

	r.Post("/api/issues", func(w http.ResponseWriter, req *http.Request) {
		body := record(req)
		resp := map[string]any{
			"id":            issueID,
			"identifier":    "SPX-42",
			"title":         body["title"],
			"status":        "todo",
			"assignee_type": body["assignee_type"],
			"assignee_id":   body["assignee_id"],
		}
		if body["suppress_run"] != true {
			resp["program_run_id"] = runID
		}
		writeJSON(w, http.StatusCreated, resp)
	})
	r.Put("/api/issues/{id}", func(w http.ResponseWriter, req *http.Request) {
		body := record(req)
		resp := map[string]any{
			"id":            issueID,
			"identifier":    "SPX-42",
			"title":         "Program Issue",
			"status":        "todo",
			"assignee_type": body["assignee_type"],
			"assignee_id":   body["assignee_id"],
		}
		if body["suppress_run"] != true {
			resp["program_run_id"] = runID
		}
		writeJSON(w, http.StatusOK, resp)
	})
	r.Get("/api/issues/{id}", func(w http.ResponseWriter, req *http.Request) {
		record(req)
		writeJSON(w, http.StatusOK, map[string]any{
			"id":              issueID,
			"identifier":      "SPX-42",
			"title":           "Program Issue",
			"status":          "todo",
			"assignee_type":   "program",
			"assignee_id":     progID,
			"pinned_comments": []any{},
		})
	})
	r.Post("/api/issues/{id}/comments", func(w http.ResponseWriter, req *http.Request) {
		body := record(req)
		writeJSON(w, http.StatusCreated, map[string]any{
			"id":          commentID,
			"issue_id":    issueID,
			"author_type": "member",
			"author_id":   "user-1",
			"content":     body["content"],
			"type":        "comment",
			"trigger_outcomes": []map[string]any{
				{
					"target_type":    "program",
					"target_id":      progID,
					"status":         "queued",
					"reason_code":    "",
					"program_run_id": runID,
				},
			},
		})
	})
	r.Get("/api/issues/{id}/comments", func(w http.ResponseWriter, req *http.Request) {
		record(req)
		if req.URL.Query().Get("thread") != "" {
			writeJSON(w, http.StatusOK, []map[string]any{
				{
					"id":             commentID,
					"author_type":    "program",
					"author_id":      progID,
					"program_id":     progID,
					"run_id":         runID,
					"program_run_id": runID,
					"content":        `{"stdout":"` + secretOut + `","stderr":"","exitcode":0}`,
					"type":           "comment",
					"program_result": map[string]any{
						"program_id":   progID,
						"program_name": "deploy-check",
						"run_id":       runID,
						"state":        "succeeded",
						"exitcode":     0,
					},
				},
			})
			return
		}
		writeJSON(w, http.StatusOK, []map[string]any{
			{
				"id":                commentID,
				"author_type":       "program",
				"author_id":         progID,
				"program_id":        progID,
				"run_id":            runID,
				"program_run_id":    runID,
				"content":           "Program result: deploy-check (succeeded, exit 0)",
				"content_truncated": true,
				"type":              "comment",
			},
		})
	})
	r.Mount("/", base)

	svc := New(Config{Backend: r})
	svc.onCallLogged = func(p db.InsertMCPCallLogParams) {
		logged = append(logged, p)
	}

	roPAT := middleware.PATAuth{
		UserID:      "user-1",
		WorkspaceID: "ws-1",
		Scopes:      []string{auth.PATScopeMCPRead},
	}
	rwPAT := middleware.PATAuth{
		UserID:      "user-1",
		WorkspaceID: "ws-1",
		Scopes:      []string{auth.PATScopeMCPRead, auth.PATScopeMCPWrite},
	}

	callTool := func(pat middleware.PATAuth, id int, toolName string, args map[string]any) (map[string]any, bool) {
		rec := postMCP(t, svc, "/w/acme/mcp", pat, map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      toolName,
				"arguments": args,
			},
		})
		return decodeToolPayload(t, rec)
	}

	// 1. Tool discovery: schemas advertise Program support and suppress_run on write tools.
	rwTools := toolsForScopes(rwPAT.Scopes)
	var sawCreateProgram, sawUpdateSuppress, sawCommentProgram bool
	for _, tool := range rwTools {
		name := stringVal(tool["name"])
		raw, _ := json.Marshal(tool)
		s := string(raw)
		switch name {
		case toolCreateIssue:
			if strings.Contains(s, "program") && strings.Contains(s, "suppress_run") {
				sawCreateProgram = true
			}
		case toolUpdateIssue:
			if strings.Contains(s, "program") && strings.Contains(s, "suppress_run") {
				sawUpdateSuppress = true
			}
		case toolAddComment:
			if strings.Contains(s, "mention://program/") {
				sawCommentProgram = true
			}
		}
	}
	if !sawCreateProgram || !sawUpdateSuppress || !sawCommentProgram {
		t.Fatalf("expected updated Program tool schemas: create=%v update=%v comment=%v",
			sawCreateProgram, sawUpdateSuppress, sawCommentProgram)
	}

	// 2. Read-only PAT cannot call create_issue, update_issue, or add_comment.
	callsBefore := len(calls)
	for i, tc := range []struct {
		tool string
		args map[string]any
	}{
		{toolCreateIssue, map[string]any{"title": "Blocked", "assignee_type": "program", "assignee_id": progID}},
		{toolUpdateIssue, map[string]any{"issue": "SPX-42", "assignee_type": "program", "assignee_id": progID}},
		{toolAddComment, map[string]any{"issue": "SPX-42", "content": "[@p](mention://program/" + progID + ")"}},
	} {
		payload, isErr := callTool(roPAT, 10+i, tc.tool, tc.args)
		if !isErr {
			t.Fatalf("read-only %s should be rejected, got %#v", tc.tool, payload)
		}
	}
	if len(calls) != callsBefore {
		t.Fatalf("read-only write rejections should not invoke backend, got %d extra calls", len(calls)-callsBefore)
	}

	// 3. Workspace isolation: PAT pinned to ws-1 cannot invoke ws-2.
	if payload, isErr := callTool(rwPAT, 20, toolCreateIssue, map[string]any{
		"workspace":     "ws-2",
		"title":         "Foreign",
		"assignee_type": "program",
		"assignee_id":   progID,
	}); !isErr {
		t.Fatalf("expected workspace isolation denial for ws-2, got %#v", payload)
	}

	// 4. Direct invocation: list_programs -> create_issue (with suppress_run) -> update_issue -> add_comment (idempotent).
	if payload, isErr := callTool(rwPAT, 21, toolListPrograms, map[string]any{}); isErr {
		t.Fatalf("list_programs failed: %#v", payload)
	}

	if payload, isErr := callTool(rwPAT, 22, toolCreateIssue, map[string]any{
		"title":         "Suppressed Program Issue",
		"assignee_type": "program",
		"assignee_id":   progID,
		"suppress_run":  true,
	}); isErr {
		t.Fatalf("create_issue failed: %#v", payload)
	}
	lastCall := calls[len(calls)-1]
	if lastCall.Path != "/api/issues" || lastCall.Body["assignee_type"] != "program" || lastCall.Body["suppress_run"] != true {
		t.Fatalf("unexpected create_issue backend call: %#v", lastCall)
	}

	if payload, isErr := callTool(rwPAT, 23, toolUpdateIssue, map[string]any{
		"issue":         "SPX-42",
		"assignee_type": "program",
		"assignee_id":   progID,
		"suppress_run":  false,
	}); isErr {
		t.Fatalf("update_issue failed: %#v", payload)
	}
	lastCall = calls[len(calls)-1]
	if lastCall.Method != http.MethodPut || lastCall.Body["suppress_run"] != false {
		t.Fatalf("unexpected update_issue backend call: %#v", lastCall)
	}

	// Idempotent add_comment with a secret token in body to also test audit redaction.
	commentSecret := "ghp_1234567890abcdefghijklmnopqrstuvwx"
	for attempt := 0; attempt < 2; attempt++ {
		if payload, isErr := callTool(rwPAT, 30+attempt, toolAddComment, map[string]any{
			"issue":           "SPX-42",
			"content":         "Run [@deploy-check](mention://program/" + progID + ") token=" + commentSecret,
			"idempotency_key": "mcp-idem-key-1",
		}); isErr {
			t.Fatalf("add_comment attempt %d failed: %#v", attempt, payload)
		}
		lastCall = calls[len(calls)-1]
		if lastCall.IdemKey != "mcp-idem-key-1" {
			t.Fatalf("expected Idempotency-Key header forwarded, got %q", lastCall.IdemKey)
		}
	}

	// 5. get_issue summary mode vs full thread read.
	summaryPayload, isErr := callTool(roPAT, 40, toolGetIssue, map[string]any{"issue": "SPX-42"})
	if isErr {
		t.Fatalf("get_issue summary failed: %#v", summaryPayload)
	}
	summaryBytes, _ := json.Marshal(summaryPayload)
	if strings.Contains(string(summaryBytes), secretOut) || !strings.Contains(string(summaryBytes), "Program result: deploy-check") {
		t.Fatalf("expected safe summary without raw output, got: %s", string(summaryBytes))
	}

	threadPayload, isErr := callTool(roPAT, 41, toolGetIssue, map[string]any{"issue": "SPX-42", "thread_id": commentID})
	if isErr {
		t.Fatalf("get_issue thread failed: %#v", threadPayload)
	}
	threadBytes, _ := json.Marshal(threadPayload)
	if !strings.Contains(string(threadBytes), secretOut) || !strings.Contains(string(threadBytes), `"program_id"`) || !strings.Contains(string(threadBytes), `"run_id"`) {
		t.Fatalf("expected full thread result with program_id and run_id, got: %s", string(threadBytes))
	}

	// 6. Audit logs must redact secrets in comment summary and never leak Program stdout.
	for _, entry := range logged {
		if strings.Contains(entry.Summary, commentSecret) || strings.Contains(entry.ErrorMessage, commentSecret) {
			t.Fatalf("audit log leaked comment secret: %#v", entry)
		}
		if strings.Contains(entry.Summary, secretOut) || strings.Contains(entry.ErrorMessage, secretOut) {
			t.Fatalf("audit log leaked Program stdout: %#v", entry)
		}
	}
}
