package publicmcp

import (
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/middleware"
)

// Program Autopilot MCP boundary (SPX-64, AC16).

func programAutopilotReadOnlyPAT() middleware.PATAuth {
	return middleware.PATAuth{
		UserID:      "user-1",
		WorkspaceID: "ws-1",
		Scopes:      []string{auth.PATScopeMCPRead},
	}
}

func programAutopilotCallTool(
	t *testing.T,
	svc *Service,
	pat middleware.PATAuth,
	id int,
	name string,
	args map[string]any,
) (map[string]any, bool) {
	t.Helper()
	rec := postMCP(t, svc, "/w/acme/mcp", pat, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	return decodeToolPayload(t, rec)
}

// AC16: public MCP gains no Autopilot write. No tool can create, retarget or
// trigger a Program Autopilot, so no MCP caller can forge a Program origin.
func TestPublicMCPExposesNoAutopilotTool(t *testing.T) {
	var calls []recordedCall
	svc := newProgramFixService(t, &calls)

	for _, scopes := range [][]string{programFixPAT().Scopes, programAutopilotReadOnlyPAT().Scopes} {
		for _, tool := range toolsForScopes(scopes) {
			name, _ := tool["name"].(string)
			if strings.Contains(strings.ToLower(name), "autopilot") {
				t.Fatalf("public MCP must advertise no autopilot tool, found %q", name)
			}
		}
	}

	for i, name := range []string{
		"create_autopilot", "update_autopilot", "trigger_autopilot",
		"run_autopilot", "get_autopilot_run", "list_autopilots",
	} {
		payload, isErr := programAutopilotCallTool(t, svc, programFixPAT(), 100+i, name, map[string]any{
			"assignee_type": "program",
			"assignee_id":   "prog-1",
		})
		if !isErr {
			t.Fatalf("tool %q must not exist, got %#v", name, payload)
		}
	}
	if len(calls) != 0 {
		t.Fatalf("no autopilot tool may reach the backend, got %+v", calls)
	}
}

// AC16: a read-only scope grants no write, including no Program Run that could
// carry an Autopilot origin.
func TestPublicMCPReadOnlyScopeGrantsNoProgramWrite(t *testing.T) {
	var calls []recordedCall
	svc := newProgramFixService(t, &calls)

	for i, tc := range []struct {
		tool string
		args map[string]any
	}{
		{toolRunProgram, map[string]any{
			"program_id": "prog-1", "project_id": "proj-1", "idempotency_key": "ro-key",
		}},
		{toolCreateProgram, map[string]any{"name": "X", "script": "echo hi\n"}},
		{toolCancelProgramRun, map[string]any{"run_id": "run-1"}},
	} {
		payload, isErr := programAutopilotCallTool(t, svc, programAutopilotReadOnlyPAT(), 200+i, tc.tool, tc.args)
		if !isErr {
			t.Fatalf("read-only %s must be refused, got %#v", tc.tool, payload)
		}
	}
	if len(calls) != 0 {
		t.Fatalf("a refused write must not reach the backend, got %+v", calls)
	}

	// The read tools stay available to the same token.
	if _, isErr := programAutopilotCallTool(t, svc, programAutopilotReadOnlyPAT(), 210, toolListPrograms, map[string]any{}); isErr {
		t.Fatalf("a read-only token must keep the program read tools")
	}
}

// AC16: an existing Program tool cannot reach an Autopilot run it is not
// authorized for — every Program call stays on a Program path and inside the
// caller's workspace scope, where the handler authorization applies.
func TestPublicMCPProgramToolsStayOnProgramPaths(t *testing.T) {
	var calls []recordedCall
	svc := newProgramFixService(t, &calls)

	// An Autopilot run id handed to the Program Run tool resolves through the
	// Program Run endpoint only.
	if _, isErr := programAutopilotCallTool(t, svc, programFixPAT(), 300, toolGetProgramRun, map[string]any{
		"run_id": "01a28314-f452-7c4a-b140-ea81393a1092",
	}); isErr {
		t.Fatalf("get_program_run must resolve through the program run endpoint")
	}
	if len(calls) == 0 {
		t.Fatalf("expected the program run read to reach the backend")
	}
	for _, c := range calls {
		if strings.Contains(strings.ToLower(c.Path), "autopilot") {
			t.Fatalf("a program tool reached an autopilot path: %s", c.Path)
		}
	}

	// The same tool cannot read a Run in a workspace the token is not pinned to.
	before := len(calls)
	if payload, isErr := programAutopilotCallTool(t, svc, programFixPAT(), 301, toolGetProgramRun, map[string]any{
		"workspace": "ws-2",
		"run_id":    "01a28314-f452-7c4a-b140-ea81393a1092",
	}); !isErr {
		t.Fatalf("a foreign workspace must be refused, got %#v", payload)
	}
	for _, c := range calls[before:] {
		if strings.Contains(c.Path, "/api/program-runs/") || strings.Contains(c.Path, "/api/programs") {
			t.Fatalf("a refused foreign-workspace read must not reach a program path, got %s", c.Path)
		}
	}
}
