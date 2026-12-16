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

func newProgramMCPBackend(t *testing.T, calls *[]recordedCall) http.Handler {
	t.Helper()
	r := chi.NewRouter()
	base := newFakeBackend(t, calls)

	writeJSON := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	record := func(req *http.Request) map[string]any {
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		*calls = append(*calls, recordedCall{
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

	r.Get("/api/programs", func(w http.ResponseWriter, req *http.Request) {
		record(req)
		writeJSON(w, http.StatusOK, map[string]any{
			"programs": []map[string]any{
				{"id": "prog-1", "name": "deploy-check", "kind": "bash", "current_version": 1, "revision": 1},
			},
			"total": 1,
		})
	})
	r.Post("/api/programs", func(w http.ResponseWriter, req *http.Request) {
		body := record(req)
		writeJSON(w, http.StatusCreated, map[string]any{
			"id":              "prog-1",
			"name":            body["name"],
			"kind":            "bash",
			"current_version": 1,
			"revision":        1,
		})
	})
	r.Get("/api/programs/{id}", func(w http.ResponseWriter, req *http.Request) {
		record(req)
		writeJSON(w, http.StatusOK, map[string]any{
			"id":              chi.URLParam(req, "id"),
			"name":            "deploy-check",
			"kind":            "bash",
			"current_version": 1,
			"revision":        1,
		})
	})
	r.Put("/api/programs/{id}", func(w http.ResponseWriter, req *http.Request) {
		record(req)
		writeJSON(w, http.StatusOK, map[string]any{
			"id":              chi.URLParam(req, "id"),
			"name":            "deploy-check",
			"kind":            "bash",
			"current_version": 2,
			"revision":        2,
		})
	})
	r.Post("/api/programs/{id}/disable", func(w http.ResponseWriter, req *http.Request) {
		record(req)
		writeJSON(w, http.StatusOK, map[string]any{
			"id":          chi.URLParam(req, "id"),
			"name":        "deploy-check",
			"revision":    3,
			"disabled_at": "2026-01-01T00:00:00Z",
		})
	})
	r.Post("/api/programs/{id}/runs", func(w http.ResponseWriter, req *http.Request) {
		record(req)
		writeJSON(w, http.StatusCreated, map[string]any{
			"id":              "run-1",
			"program_id":      chi.URLParam(req, "id"),
			"program_version": 1,
			"state":           "queued",
			"exitcode":        nil,
		})
	})
	r.Get("/api/programs/{id}/runs", func(w http.ResponseWriter, req *http.Request) {
		record(req)
		writeJSON(w, http.StatusOK, map[string]any{
			"runs":  []map[string]any{{"id": "run-1", "state": "succeeded", "exitcode": 0}},
			"total": 1,
		})
	})
	r.Get("/api/program-runs/{id}", func(w http.ResponseWriter, req *http.Request) {
		record(req)
		writeJSON(w, http.StatusOK, map[string]any{
			"id":       chi.URLParam(req, "id"),
			"state":    "failed",
			"stdout":   "sensitive stdout body that must not enter audit log",
			"stderr":   "sensitive stderr body",
			"exitcode": nil,
		})
	})
	r.Post("/api/program-runs/{id}/cancel", func(w http.ResponseWriter, req *http.Request) {
		record(req)
		writeJSON(w, http.StatusOK, map[string]any{
			"id":       chi.URLParam(req, "id"),
			"state":    "cancelled",
			"exitcode": nil,
		})
	})
	r.Mount("/", base)
	return r
}

func TestProgramMCPToolsDiscoveryScopesAndAuditRedaction(t *testing.T) {
	var calls []recordedCall
	var logged []db.InsertMCPCallLogParams

	svc := New(Config{Backend: newProgramMCPBackend(t, &calls)})
	svc.onCallLogged = func(p db.InsertMCPCallLogParams) {
		logged = append(logged, p)
	}

	rwPAT := middleware.PATAuth{
		UserID:      "user-1",
		WorkspaceID: "ws-1",
		Scopes:      []string{auth.PATScopeMCPRead, auth.PATScopeMCPWrite},
	}

	// 1. Write-scoped token discovers all 22 tools (including all 9 Program tools).
	rec := postMCP(t, svc, "/w/acme/mcp", rwPAT, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
	})
	var listResp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	if len(listResp.Result.Tools) != 22 {
		t.Fatalf("rw tools count = %d, want 22", len(listResp.Result.Tools))
	}

	// 2. Exercise create_program with secret-like script content and verify audit log never contains script body.
	scriptSecret := "echo SECRET_SCRIPT_BODY_ghp_0123456789abcdef0123456789abcdef0123"
	rec = postMCP(t, svc, "/w/acme/mcp", rwPAT, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name": toolCreateProgram,
			"arguments": map[string]any{
				"name":   "deploy-check",
				"script": scriptSecret,
			},
		},
	})
	payload, isErr := decodeToolPayload(t, rec)
	if isErr {
		t.Fatalf("create_program failed: %v", payload)
	}

	// 3. Exercise run_program, get_program_run (with explicit null exitcode), cancel_program_run, update_program, disable_program.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{toolListPrograms, map[string]any{"include_disabled": true}},
		{toolGetProgram, map[string]any{"program_id": "prog-1"}},
		{toolUpdateProgram, map[string]any{"program_id": "prog-1", "expected_revision": 1, "script": "echo v2"}},
		{toolRunProgram, map[string]any{"program_id": "prog-1", "project_id": "proj-1", "idempotency_key": "idem-mcp-1"}},
		{toolListProgramRuns, map[string]any{"program_id": "prog-1"}},
		{toolGetProgramRun, map[string]any{"run_id": "run-1"}},
		{toolCancelProgramRun, map[string]any{"run_id": "run-1"}},
		{toolDisableProgram, map[string]any{"program_id": "prog-1", "expected_revision": 2}},
	} {
		r := postMCP(t, svc, "/w/acme/mcp", rwPAT, map[string]any{
			"jsonrpc": "2.0",
			"id":      3,
			"method":  "tools/call",
			"params":  map[string]any{"name": tc.name, "arguments": tc.args},
		})
		res, failed := decodeToolPayload(t, r)
		if failed {
			t.Fatalf("%s failed: %v", tc.name, res)
		}
		if tc.name == toolGetProgramRun {
			runObj, _ := res["run"].(map[string]any)
			if _, exists := runObj["exitcode"]; !exists || runObj["exitcode"] != nil {
				t.Fatalf("expected explicit null exitcode in get_program_run, got %v", runObj)
			}
		}
	}

	// 4. Verify audit log scrubbed script content, stdout, stderr, and tokens.
	if len(logged) < 9 {
		t.Fatalf("expected >= 9 call logs, got %d", len(logged))
	}
	for _, entry := range logged {
		joined := entry.Summary + " " + entry.ErrorMessage
		for _, forbidden := range []string{"SECRET_SCRIPT_BODY", "ghp_012345", "sensitive stdout", "sensitive stderr"} {
			if strings.Contains(joined, forbidden) {
				t.Fatalf("audit log leaked sensitive content %q in entry %+v", forbidden, entry)
			}
		}
	}
}
