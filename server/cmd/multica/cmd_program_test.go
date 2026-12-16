package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func runProgramCLICmd(t *testing.T, serverURL, wsID string, stdin string, args ...string) (string, error) {
	t.Helper()
	t.Setenv("MULTICA_SERVER_URL", serverURL)
	t.Setenv("MULTICA_WORKSPACE_ID", wsID)
	t.Setenv("MULTICA_TOKEN", "pat_cli_test_token")
	t.Setenv("HOME", t.TempDir())

	// Reset flags on program subcommands so runs don't bleed state across tests.
	resetProgramFlags := func(c *cobra.Command) {
		c.Flags().VisitAll(func(f *pflag.Flag) {
			_ = f.Value.Set(f.DefValue)
			f.Changed = false
		})
	}
	for _, sub := range programCmd.Commands() {
		resetProgramFlags(sub)
	}

	var out bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&out)
	rootCmd.SetIn(strings.NewReader(stdin))
	rootCmd.SetArgs(append([]string{"program"}, args...))
	err := rootCmd.Execute()
	rootCmd.SetIn(nil)
	rootCmd.SetArgs(nil)
	return out.String(), err
}

func TestProgramCLISubcommandsFileStdinAndNullExitCode(t *testing.T) {
	var lastMethod, lastPath string
	var lastBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastMethod = r.Method
		lastPath = r.URL.Path
		lastBody = nil
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&lastBody)
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/programs":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":              "prog-111",
				"name":            lastBody["name"],
				"kind":            "bash",
				"current_version": 1,
				"revision":        1,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/programs":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"programs": []map[string]any{
					{"id": "prog-111", "name": "p1", "kind": "bash", "current_version": 1, "revision": 1},
				},
				"total": 1,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/api/programs/prog-111":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":              "prog-111",
				"name":            "p1",
				"kind":            "bash",
				"current_version": 2,
				"revision":        2,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/programs/prog-111/runs":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":              "run-222",
				"program_id":      "prog-111",
				"program_version": 2,
				"state":           "queued",
				"exitcode":        nil,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/program-runs/run-222":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":               "run-222",
				"state":            "cancelled",
				"stdout":           "partial",
				"stderr":           "",
				"exitcode":         nil,
				"stdout_truncated": false,
				"stderr_truncated": false,
				"reason":           "cancelled",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/program-runs/run-222/cancel":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":       "run-222",
				"state":    "cancelled",
				"exitcode": nil,
				"reason":   "cancelled",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/programs/prog-111/disable":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "prog-111",
				"name":        "p1",
				"revision":    3,
				"disabled_at": "2026-01-01T00:00:00Z",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// 1. Create from file
	scriptFile := filepath.Join(t.TempDir(), "script.sh")
	if err := os.WriteFile(scriptFile, []byte("#!/usr/bin/env bash\necho hi-file\n"), 0o600); err != nil {
		t.Fatalf("write script file: %v", err)
	}
	out, err := runProgramCLICmd(t, srv.URL, "ws-1", "", "create", "--name", "p1", "--file", scriptFile, "--output", "json")
	if err != nil {
		t.Fatalf("program create --file failed: %v\n%s", err, out)
	}
	if lastMethod != http.MethodPost || lastPath != "/api/programs" || !strings.Contains(lastBody["script"].(string), "hi-file") {
		t.Fatalf("unexpected create request: %s %s %v", lastMethod, lastPath, lastBody)
	}

	// 2. Reject --file and --stdin together
	if _, err := runProgramCLICmd(t, srv.URL, "ws-1", "echo x", "create", "--name", "p2", "--file", scriptFile, "--stdin"); err == nil {
		t.Fatalf("expected error when both --file and --stdin are passed")
	}

	// 3. Update from stdin
	out, err = runProgramCLICmd(t, srv.URL, "ws-1", "echo from-stdin\n", "update", "prog-111", "--expected-revision", "1", "--stdin", "--output", "json")
	if err != nil {
		t.Fatalf("program update --stdin failed: %v\n%s", err, out)
	}
	if lastMethod != http.MethodPut || lastBody["script"] != "echo from-stdin\n" {
		t.Fatalf("unexpected update request: %s %v", lastMethod, lastBody)
	}

	// 4. Run program
	out, err = runProgramCLICmd(t, srv.URL, "ws-1", "", "run", "prog-111", "--project-id", "proj-1", "--idempotency-key", "k1", "--output", "json")
	if err != nil {
		t.Fatalf("program run failed: %v\n%s", err, out)
	}
	if lastBody["idempotency_key"] != "k1" || lastBody["project_id"] != "proj-1" {
		t.Fatalf("unexpected run body: %v", lastBody)
	}

	// 5. Result preserves explicit null exitcode in JSON
	out, err = runProgramCLICmd(t, srv.URL, "ws-1", "", "result", "run-222", "--output", "json")
	if err != nil {
		t.Fatalf("program result failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, `"exitcode": null`) {
		t.Fatalf("expected explicit null exitcode in JSON output, got:\n%s", out)
	}

	// 6. Cancel and disable
	if _, err := runProgramCLICmd(t, srv.URL, "ws-1", "", "cancel", "run-222", "--output", "json"); err != nil {
		t.Fatalf("program cancel failed: %v", err)
	}
	if _, err := runProgramCLICmd(t, srv.URL, "ws-1", "", "disable", "prog-111", "--expected-revision", "2", "--output", "json"); err != nil {
		t.Fatalf("program disable failed: %v", err)
	}
}
