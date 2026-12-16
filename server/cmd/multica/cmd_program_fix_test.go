package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func newProgramCLIFixServer(t *testing.T, requests *atomic.Int32, lastQuery *string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if lastQuery != nil {
			*lastQuery = r.URL.RawQuery
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/programs":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"programs": []map[string]any{{"id": "prog-111", "name": "p1", "kind": "bash", "current_version": 1, "revision": 1}},
				"total":    1,
			})
		case "/api/programs/prog-111":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "prog-111", "name": "p1", "kind": "bash", "current_version": 1, "revision": 1,
				"source_sha256": "abc", "source_bytes": 12, "script": "echo hi\n",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

// F08: the CLI must refuse invalid UTF-8 before it can be serialized.
func TestProgramCLIRejectsInvalidUTF8Script(t *testing.T) {
	var requests atomic.Int32
	srv := newProgramCLIFixServer(t, &requests, nil)
	defer srv.Close()

	badFile := filepath.Join(t.TempDir(), "bad.sh")
	if err := os.WriteFile(badFile, []byte("echo \xff\n"), 0o600); err != nil {
		t.Fatalf("write script file: %v", err)
	}

	if _, err := runProgramCLICmd(t, srv.URL, "ws-1", "", "create", "--name", "p1", "--file", badFile, "--output", "json"); err == nil {
		t.Fatalf("expected create to reject invalid UTF-8 script")
	}
	if _, err := runProgramCLICmd(t, srv.URL, "ws-1", "echo \xff\n", "update", "prog-111", "--expected-revision", "1", "--stdin", "--output", "json"); err == nil {
		t.Fatalf("expected update to reject invalid UTF-8 script")
	}
	if requests.Load() != 0 {
		t.Fatalf("invalid UTF-8 source must never reach the server, got %d requests", requests.Load())
	}
}

// W01: the CLI cannot invent an idempotency key on the caller's behalf.
func TestProgramCLIRunRequiresIdempotencyKey(t *testing.T) {
	var requests atomic.Int32
	srv := newProgramCLIFixServer(t, &requests, nil)
	defer srv.Close()

	out, err := runProgramCLICmd(t, srv.URL, "ws-1", "", "run", "prog-111", "--project-id", "proj-1", "--output", "json")
	if err == nil {
		t.Fatalf("expected run without --idempotency-key to fail, got:\n%s", out)
	}
	if !strings.Contains(err.Error(), "idempotency-key") {
		t.Fatalf("error should name the missing flag, got %v", err)
	}
	if requests.Load() != 0 {
		t.Fatalf("a run without a stable key must not reach the server, got %d requests", requests.Load())
	}
}

// W02: CLI list/get expose the same query parameters as the API.
func TestProgramCLIListNameFilterAndGetIncludeSource(t *testing.T) {
	var requests atomic.Int32
	var lastQuery string
	srv := newProgramCLIFixServer(t, &requests, &lastQuery)
	defer srv.Close()

	if _, err := runProgramCLICmd(t, srv.URL, "ws-1", "", "list", "--name", "deploy", "--limit", "1", "--output", "json"); err != nil {
		t.Fatalf("program list --name failed: %v", err)
	}
	if !strings.Contains(lastQuery, "name=deploy") || !strings.Contains(lastQuery, "limit=1") {
		t.Fatalf("list query must carry name and limit, got %q", lastQuery)
	}

	if _, err := runProgramCLICmd(t, srv.URL, "ws-1", "", "get", "prog-111", "--include-source", "--output", "json"); err != nil {
		t.Fatalf("program get --include-source failed: %v", err)
	}
	if !strings.Contains(lastQuery, "include_source=true") {
		t.Fatalf("get query must request source, got %q", lastQuery)
	}

	if _, err := runProgramCLICmd(t, srv.URL, "ws-1", "", "get", "prog-111", "--output", "json"); err != nil {
		t.Fatalf("program get failed: %v", err)
	}
	if strings.Contains(lastQuery, "include_source") {
		t.Fatalf("source must stay opt-in, got %q", lastQuery)
	}
}
