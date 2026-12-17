package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/multica-ai/multica/server/internal/cli"
)

func resetCobraTreeFlags(c *cobra.Command) {
	c.Flags().VisitAll(func(f *pflag.Flag) {
		if sv, ok := f.Value.(pflag.SliceValue); ok {
			_ = sv.Replace(nil)
		} else {
			_ = f.Value.Set(f.DefValue)
		}
		f.Changed = false
	})
	for _, sub := range c.Commands() {
		resetCobraTreeFlags(sub)
	}
}

func runIssueCLICapture(t *testing.T, serverURL, wsID string, args ...string) (string, string, error) {
	t.Helper()
	t.Setenv("MULTICA_SERVER_URL", serverURL)
	t.Setenv("MULTICA_WORKSPACE_ID", wsID)
	t.Setenv("MULTICA_TOKEN", "pat_cli_test_token")
	t.Setenv("HOME", t.TempDir())

	resetCobraTreeFlags(issueCmd)

	origStdout, origStderr := os.Stdout, os.Stderr
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stderr pipe: %v", err)
	}
	os.Stdout = outW
	os.Stderr = errW
	defer func() {
		os.Stdout = origStdout
		os.Stderr = origStderr
	}()

	rootCmd.SetArgs(append([]string{"issue"}, args...))
	runErr := rootCmd.Execute()
	rootCmd.SetArgs(nil)

	_ = outW.Close()
	_ = errW.Close()
	var stdoutBuf, stderrBuf bytes.Buffer
	_, _ = io.Copy(&stdoutBuf, outR)
	_, _ = io.Copy(&stderrBuf, errR)
	_ = outR.Close()
	_ = errR.Close()
	return stdoutBuf.String(), stderrBuf.String(), runErr
}

func TestResolveAssigneeExplicitProgramAndCollisionRefusal(t *testing.T) {
	const (
		wsID         = "11111111-1111-4111-8111-111111111111"
		agentID      = "22222222-2222-4222-8222-222222222222"
		progDeployID = "33333333-3333-4333-8333-333333333333"
		progLintID   = "44444444-4444-4444-8444-444444444444"
		progDisabled = "55555555-5555-4555-8555-555555555555"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/workspaces/" + wsID + "/members":
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		case "/api/agents":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": agentID, "name": "Deploy"},
			})
		case "/api/squads":
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		case "/api/programs":
			programs := []map[string]any{
				{"id": progDeployID, "name": "Deploy", "kind": "bash", "current_version": 1},
				{"id": progLintID, "name": "LintChecks", "kind": "bash", "current_version": 1},
			}
			if r.URL.Query().Get("include_disabled") == "true" {
				programs = append(programs, map[string]any{
					"id":          progDisabled,
					"name":        "OldScript",
					"kind":        "bash",
					"disabled_at": "2026-01-01T00:00:00Z",
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"programs": programs})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := cli.NewAPIClient(srv.URL, wsID, "pat_test")
	ctx := context.Background()

	// Explicit typed selector resolves to Program.
	gotType, gotID, err := resolveAssignee(ctx, client, "program:"+progDeployID, issueAssigneeKinds)
	if err != nil {
		t.Fatalf("explicit program selector: %v", err)
	}
	if gotType != "program" || gotID != progDeployID {
		t.Fatalf("got (%q, %q), want (program, %q)", gotType, gotID, progDeployID)
	}

	// Canonical mention link resolves to Program.
	gotType, gotID, err = resolveAssignee(ctx, client, "[@Deploy](mention://program/"+progDeployID+")", issueAssigneeKinds)
	if err != nil {
		t.Fatalf("canonical program mention selector: %v", err)
	}
	if gotType != "program" || gotID != progDeployID {
		t.Fatalf("got (%q, %q), want (program, %q)", gotType, gotID, progDeployID)
	}

	// Explicit ID resolution works for Program UUID and typed program:<uuid>.
	for _, input := range []string{progLintID, "program:" + progLintID} {
		gotType, gotID, err = resolveAssigneeByID(ctx, client, input, issueAssigneeKinds)
		if err != nil {
			t.Fatalf("resolveAssigneeByID(%q): %v", input, err)
		}
		if gotType != "program" || gotID != progLintID {
			t.Fatalf("resolveAssigneeByID(%q) = (%q, %q)", input, gotType, gotID)
		}
	}

	// Non-UUID program: selector fails closed.
	if _, _, err := resolveAssignee(ctx, client, "program:Deploy", issueAssigneeKinds); err == nil {
		t.Fatalf("expected error for non-UUID program:Deploy selector")
	}

	// Plain name collision between Agent "Deploy" and Program "Deploy" refuses ambiguously.
	if _, _, err := resolveAssignee(ctx, client, "Deploy", issueAssigneeKinds); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguous collision error for Deploy, got: %v", err)
	}

	// Plain or fuzzy name matching ONLY a Program refuses and requires explicit program:<uuid>.
	for _, query := range []string{"LintChecks", "Lint"} {
		if _, _, err := resolveAssignee(ctx, client, query, issueAssigneeKinds); err == nil || !strings.Contains(err.Error(), "requires explicit selection") {
			t.Fatalf("expected explicit-selection refusal for %q, got: %v", query, err)
		}
	}

	// Disabled Program cannot be selected.
	if _, _, err := resolveAssignee(ctx, client, "program:"+progDisabled, issueAssigneeKinds); err == nil {
		t.Fatalf("expected disabled program to be rejected")
	}

	// Non-program fields reject program:<uuid>.
	if _, _, err := resolveAssignee(ctx, client, "program:"+progDeployID, memberOrAgentKinds); err == nil {
		t.Fatalf("expected memberOrAgentKinds to reject program selector")
	}
}

func TestIssueCLIProgramAssignCommentAndResultDisplay(t *testing.T) {
	const (
		wsID       = "11111111-1111-4111-8111-111111111111"
		issueID    = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		progAID    = "33333333-3333-4333-8333-333333333333"
		progBID    = "44444444-4444-4444-8444-444444444444"
		progDisID  = "55555555-5555-4555-8555-555555555555"
		runAssignA = "66666666-6666-4666-8666-666666666666"
		runMention = "77777777-7777-4777-8777-777777777777"
		commentID  = "88888888-8888-4888-8888-888888888888"
	)

	var lastCreateBody, lastUpdateBody, lastCommentBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body map[string]any
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/programs":
			progs := []map[string]any{
				{"id": progAID, "name": "BuildCheck", "kind": "bash", "current_version": 1},
				{"id": progBID, "name": "DeployCheck", "kind": "bash", "current_version": 2},
			}
			if r.URL.Query().Get("include_disabled") == "true" {
				progs = append(progs, map[string]any{
					"id":          progDisID,
					"name":        "ArchivedCheck",
					"kind":        "bash",
					"disabled_at": "2026-01-01T00:00:00Z",
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"programs": progs})
		case r.Method == http.MethodPost && r.URL.Path == "/api/issues":
			lastCreateBody = body
			resp := map[string]any{
				"id":            issueID,
				"identifier":    "SPX-99",
				"title":         body["title"],
				"status":        "todo",
				"priority":      "none",
				"assignee_type": body["assignee_type"],
				"assignee_id":   body["assignee_id"],
			}
			if body["suppress_run"] != true {
				resp["program_run_id"] = runAssignA
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(resp)
		case r.Method == http.MethodGet && r.URL.Path == "/api/issues/SPX-99":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            issueID,
				"identifier":    "SPX-99",
				"title":         "Program task",
				"status":        "todo",
				"priority":      "none",
				"assignee_type": "program",
				"assignee_id":   progAID,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/issues/"+issueID:
			lastUpdateBody = body
			resp := map[string]any{
				"id":            issueID,
				"identifier":    "SPX-99",
				"title":         "Program task",
				"status":        "todo",
				"priority":      "none",
				"assignee_type": body["assignee_type"],
				"assignee_id":   body["assignee_id"],
			}
			if body["suppress_run"] != true {
				resp["program_run_id"] = runAssignA
			}
			_ = json.NewEncoder(w).Encode(resp)
		case r.Method == http.MethodPost && r.URL.Path == "/api/issues/"+issueID+"/comments":
			lastCommentBody = body
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          commentID,
				"issue_id":    issueID,
				"author_type": "member",
				"author_id":   "99999999-9999-4999-8999-999999999999",
				"content":     body["content"],
				"type":        "comment",
				"trigger_outcomes": []map[string]any{
					{
						"target_type":    "program",
						"target_id":      progAID,
						"status":         "queued",
						"reason_code":    "",
						"program_run_id": runMention,
					},
					{
						"target_type": "program",
						"target_id":   progBID,
						"status":      "blocked",
						"reason_code": "program_disabled",
					},
				},
			})
		case r.Method == http.MethodGet && (r.URL.Path == "/api/issues/"+issueID+"/comments" || r.URL.Path == "/api/issues/SPX-99/comments"):
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":             commentID,
					"issue_id":       issueID,
					"author_type":    "program",
					"author_id":      progDisID,
					"program_id":     progDisID,
					"run_id":         runMention,
					"program_run_id": runMention,
					"content":        `{"stdout":"ok\n","stderr":"warn","exitcode":0}`,
					"type":           "comment",
					"parent_id":      nil,
					"created_at":     "2026-06-01T12:00:00Z",
					"updated_at":     "2026-06-01T12:00:00Z",
					"program_result": map[string]any{
						"program_id":       progDisID,
						"program_name":     "ArchivedCheck",
						"program_disabled": true,
						"run_id":           runMention,
						"state":            "succeeded",
						"exitcode":         0,
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// 1. issue create with explicit program:<uuid> reports program_run_id on JSON and stderr.
	stdout, stderr, err := runIssueCLICapture(t, srv.URL, wsID,
		"create", "--title", "Program task", "--assignee", "program:"+progAID, "--output", "json",
	)
	if err != nil {
		t.Fatalf("issue create: %v (stderr=%s)", err, stderr)
	}
	if lastCreateBody["assignee_type"] != "program" || lastCreateBody["assignee_id"] != progAID {
		t.Fatalf("unexpected create payload: %#v", lastCreateBody)
	}
	if !strings.Contains(stdout, runAssignA) || !strings.Contains(stderr, "Program run queued: "+runAssignA) {
		t.Fatalf("expected run ID %s in stdout & stderr; stdout=%s stderr=%s", runAssignA, stdout, stderr)
	}

	// 2. issue assign --to program:<uuid> --no-start sends suppress_run and displays program name.
	stdout, stderr, err = runIssueCLICapture(t, srv.URL, wsID,
		"assign", "SPX-99", "--to", "program:"+progBID, "--no-start", "--output", "table",
	)
	if err != nil {
		t.Fatalf("issue assign: %v (stderr=%s)", err, stderr)
	}
	if lastUpdateBody["assignee_type"] != "program" || lastUpdateBody["assignee_id"] != progBID || lastUpdateBody["suppress_run"] != true {
		t.Fatalf("unexpected assign payload: %#v", lastUpdateBody)
	}
	if !strings.Contains(stderr, "program:DeployCheck") {
		t.Fatalf("expected program display name in stderr, got: %s", stderr)
	}

	// 3. issue comment add surfaces queued and blocked Program trigger outcomes.
	mentionBody := "Run [@BuildCheck](mention://program/" + progAID + ") and [@DeployCheck](mention://program/" + progBID + ")"
	stdout, stderr, err = runIssueCLICapture(t, srv.URL, wsID,
		"comment", "add", "SPX-99", "--content", mentionBody, "--output", "json",
	)
	if err != nil {
		t.Fatalf("issue comment add: %v (stderr=%s)", err, stderr)
	}
	if lastCommentBody["content"] != mentionBody {
		t.Fatalf("unexpected comment body: %#v", lastCommentBody)
	}
	if !strings.Contains(stderr, "Program run queued: "+runMention) {
		t.Fatalf("expected queued Program run in stderr, got: %s", stderr)
	}
	if !strings.Contains(stderr, "Mention not triggered: program "+progBID+" was blocked (program_disabled)") {
		t.Fatalf("expected blocked Program mention in stderr, got: %s", stderr)
	}
	if !strings.Contains(stdout, `"program_run_id"`) {
		t.Fatalf("expected program_run_id in JSON stdout, got: %s", stdout)
	}

	// 4. issue comment list --output json --compact preserves exact 3-key JSON and IDs.
	stdout, stderr, err = runIssueCLICapture(t, srv.URL, wsID,
		"comment", "list", "SPX-99", "--output", "json", "--compact",
	)
	if err != nil {
		t.Fatalf("issue comment list json: %v (stderr=%s)", err, stderr)
	}
	var comments []map[string]any
	if err := json.Unmarshal([]byte(stdout), &comments); err != nil || len(comments) != 1 {
		t.Fatalf("unmarshal compact comments: err=%v stdout=%s", err, stdout)
	}
	if comments[0]["program_id"] != progDisID || comments[0]["run_id"] != runMention {
		t.Fatalf("missing program_id/run_id in compact JSON: %#v", comments[0])
	}
	var bodyObj map[string]any
	if err := json.Unmarshal([]byte(strVal(comments[0], "content")), &bodyObj); err != nil || len(bodyObj) != 3 {
		t.Fatalf("expected exact 3-key JSON content, got: %q", comments[0]["content"])
	}

	// 5. issue comment list --output table shows disabled Program attribution and exit state.
	stdout, stderr, err = runIssueCLICapture(t, srv.URL, wsID,
		"comment", "list", "SPX-99", "--output", "table",
	)
	if err != nil {
		t.Fatalf("issue comment list table: %v (stderr=%s)", err, stderr)
	}
	if !strings.Contains(stdout, "program:ArchivedCheck") || !strings.Contains(stdout, "exit=0") {
		t.Fatalf("expected program attribution and exit=0 in table output, got:\n%s", stdout)
	}
}
