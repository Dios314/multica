package publicmcp

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/middleware"
)

func newProgramFixService(t *testing.T, calls *[]recordedCall) *Service {
	t.Helper()
	return New(Config{Backend: newProgramMCPBackend(t, calls)})
}

func programFixPAT() middleware.PATAuth {
	return middleware.PATAuth{
		UserID:      "user-1",
		WorkspaceID: "ws-1",
		Scopes:      []string{auth.PATScopeMCPRead, auth.PATScopeMCPWrite},
	}
}

// W01: MCP must not invent an idempotency key for the caller.
func TestProgramMCPRunRequiresIdempotencyKey(t *testing.T) {
	var calls []recordedCall
	svc := newProgramFixService(t, &calls)

	rec := postMCP(t, svc, "/w/acme/mcp", programFixPAT(), map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": toolRunProgram, "arguments": map[string]any{
			"program_id": "prog-1", "project_id": "proj-1",
		}},
	})
	payload, isErr := decodeToolPayload(t, rec)
	if !isErr {
		t.Fatalf("run_program without idempotency_key must fail, got %v", payload)
	}
	if got := programFixCallsWithPath(calls, "/api/programs/prog-1/runs"); len(got) != 0 {
		t.Fatalf("a run without a stable key must not reach the backend, got %+v", got)
	}

	rec = postMCP(t, svc, "/w/acme/mcp", programFixPAT(), map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": toolRunProgram, "arguments": map[string]any{
			"program_id": "prog-1", "project_id": "proj-1", "idempotency_key": "mcp-key-1",
		}},
	})
	if _, isErr := decodeToolPayload(t, rec); isErr {
		t.Fatalf("run_program with idempotency_key failed")
	}
	runCalls := programFixCallsWithPath(calls, "/api/programs/prog-1/runs")
	if len(runCalls) != 1 {
		t.Fatalf("expected one backend run call, got %d", len(runCalls))
	}
	if runCalls[0].IdemKey != "mcp-key-1" || runCalls[0].Body["idempotency_key"] != "mcp-key-1" {
		t.Fatalf("idempotency key must be forwarded in header and body, got %+v", runCalls[0])
	}
}

// W02: MCP exposes the same name filter and manager-gated source access as the API.
func TestProgramMCPForwardsNameFilterAndSourceAccess(t *testing.T) {
	var calls []recordedCall
	svc := newProgramFixService(t, &calls)

	rec := postMCP(t, svc, "/w/acme/mcp", programFixPAT(), map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": toolListPrograms, "arguments": map[string]any{
			"name": "deploy", "limit": 1,
		}},
	})
	if _, isErr := decodeToolPayload(t, rec); isErr {
		t.Fatalf("list_programs with name filter failed")
	}
	listCalls := programFixCallsWithPath(calls, "/api/programs")
	if len(listCalls) != 1 || !strings.Contains(listCalls[0].Query, "name=deploy") || !strings.Contains(listCalls[0].Query, "limit=1") {
		t.Fatalf("list_programs must forward name and limit, got %+v", listCalls)
	}

	rec = postMCP(t, svc, "/w/acme/mcp", programFixPAT(), map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": toolGetProgram, "arguments": map[string]any{
			"program_id": "prog-1", "include_source": true,
		}},
	})
	if _, isErr := decodeToolPayload(t, rec); isErr {
		t.Fatalf("get_program with include_source failed")
	}
	getCalls := programFixCallsWithPath(calls, "/api/programs/prog-1")
	if len(getCalls) != 1 || !strings.Contains(getCalls[0].Query, "include_source=true") {
		t.Fatalf("get_program must forward include_source, got %+v", getCalls)
	}

	rec = postMCP(t, svc, "/w/acme/mcp", programFixPAT(), map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": toolGetProgram, "arguments": map[string]any{"program_id": "prog-1"}},
	})
	if _, isErr := decodeToolPayload(t, rec); isErr {
		t.Fatalf("get_program failed")
	}
	getCalls = programFixCallsWithPath(calls, "/api/programs/prog-1")
	if len(getCalls) != 2 || strings.Contains(getCalls[1].Query, "include_source") {
		t.Fatalf("source must stay opt-in, got %+v", getCalls)
	}
}

func TestProgramMCPToolSchemasAdvertiseRequiredKeyAndFilters(t *testing.T) {
	var calls []recordedCall
	svc := newProgramFixService(t, &calls)

	rec := postMCP(t, svc, "/w/acme/mcp", programFixPAT(), map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/list",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/list status %d", rec.Code)
	}
	var listResp struct {
		Result struct {
			Tools []struct {
				Name        string         `json:"name"`
				InputSchema map[string]any `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}

	schemas := map[string]map[string]any{}
	for _, tool := range listResp.Result.Tools {
		schemas[tool.Name] = tool.InputSchema
	}

	runSchema, ok := schemas[toolRunProgram]
	if !ok {
		t.Fatalf("run_program missing from discovery")
	}
	if !schemaRequires(runSchema, "idempotency_key") {
		t.Fatalf("run_program must require idempotency_key, got %v", runSchema["required"])
	}

	for tool, prop := range map[string]string{
		toolListPrograms: "name",
		toolGetProgram:   "include_source",
	} {
		schema, ok := schemas[tool]
		if !ok {
			t.Fatalf("%s missing from discovery", tool)
		}
		props, _ := schema["properties"].(map[string]any)
		if _, has := props[prop]; !has {
			t.Fatalf("%s must expose %q, got %v", tool, prop, props)
		}
	}
}

func programFixCallsWithPath(calls []recordedCall, path string) []recordedCall {
	out := make([]recordedCall, 0, len(calls))
	for _, c := range calls {
		if c.Path == path {
			out = append(out, c)
		}
	}
	return out
}

func schemaRequires(schema map[string]any, field string) bool {
	required, _ := schema["required"].([]any)
	for _, raw := range required {
		if s, ok := raw.(string); ok && s == field {
			return true
		}
	}
	return false
}
