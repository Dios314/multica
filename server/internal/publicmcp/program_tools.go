package publicmcp

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const (
	toolListPrograms     = "list_programs"
	toolGetProgram       = "get_program"
	toolCreateProgram    = "create_program"
	toolUpdateProgram    = "update_program"
	toolDisableProgram   = "disable_program"
	toolRunProgram       = "run_program"
	toolListProgramRuns  = "list_program_runs"
	toolGetProgramRun    = "get_program_run"
	toolCancelProgramRun = "cancel_program_run"
)

func programToolSpecs(
	wsProp map[string]any,
	strProp func(string) map[string]any,
	intProp func(string) map[string]any,
	boolProp func(string) map[string]any,
	readAnnotations map[string]any,
	writeAnnotations func(bool) map[string]any,
) []toolSpec {
	return []toolSpec{
		{
			name:  toolListPrograms,
			write: false,
			definition: map[string]any{
				"name":        toolListPrograms,
				"description": "List reusable Bash programs in a workspace.",
				"annotations": readAnnotations,
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"workspace":        wsProp,
						"name":             strProp("Case-insensitive program name substring filter."),
						"include_disabled": boolProp("Include disabled programs (default false)."),
						"limit":            intProp("Page size (default 50, max 100)."),
						"offset":           intProp("Pagination offset (default 0)."),
					},
				},
			},
		},
		{
			name:  toolGetProgram,
			write: false,
			definition: map[string]any{
				"name":        toolGetProgram,
				"description": "Get metadata, current version, revision, and source digest of a reusable Bash program.",
				"annotations": readAnnotations,
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"workspace":      wsProp,
						"program_id":     strProp("Program UUID."),
						"include_source": boolProp("Include the Bash script source; only program managers may read it."),
					},
					"required": []string{"program_id"},
				},
			},
		},
		{
			name:  toolCreateProgram,
			write: true,
			definition: map[string]any{
				"name":        toolCreateProgram,
				"description": "Create a workspace-scoped reusable Bash program.",
				"annotations": writeAnnotations(false),
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"workspace":   wsProp,
						"name":        strProp("Workspace-unique program name."),
						"description": strProp("Optional program description."),
						"script":      strProp("UTF-8 Bash script content (up to 64 KiB)."),
					},
					"required": []string{"name", "script"},
				},
			},
		},
		{
			name:  toolUpdateProgram,
			write: true,
			definition: map[string]any{
				"name":        toolUpdateProgram,
				"description": "Update a Bash program's name, description, or script using expected_revision optimistic concurrency.",
				"annotations": writeAnnotations(true),
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"workspace":         wsProp,
						"program_id":        strProp("Program UUID."),
						"expected_revision": intProp("Current program revision from get_program."),
						"name":              strProp("Optional updated program name."),
						"description":       strProp("Optional updated description."),
						"script":            strProp("Optional replacement Bash script content."),
					},
					"required": []string{"program_id", "expected_revision"},
				},
			},
		},
		{
			name:  toolDisableProgram,
			write: true,
			definition: map[string]any{
				"name":        toolDisableProgram,
				"description": "Disable a reusable Bash program so no new runs are admitted and queued runs are fenced.",
				"annotations": writeAnnotations(true),
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"workspace":         wsProp,
						"program_id":        strProp("Program UUID."),
						"expected_revision": intProp("Current program revision from get_program."),
					},
					"required": []string{"program_id", "expected_revision"},
				},
			},
		},
		{
			name:  toolRunProgram,
			write: true,
			definition: map[string]any{
				"name":        toolRunProgram,
				"description": "Manually execute a Bash program against a project's authorized local directory.",
				"annotations": writeAnnotations(false),
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"workspace":           wsProp,
						"program_id":          strProp("Program UUID."),
						"project_id":          strProp("Target project UUID."),
						"project_resource_id": strProp("Optional target local_directory project resource UUID."),
						"idempotency_key":     strProp("Caller-stable idempotency key so a repeated request returns the original run."),
					},
					"required": []string{"program_id", "project_id", "idempotency_key"},
				},
			},
		},
		{
			name:  toolListProgramRuns,
			write: false,
			definition: map[string]any{
				"name":        toolListProgramRuns,
				"description": "List runs of a Bash program visible to the caller.",
				"annotations": readAnnotations,
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"workspace":  wsProp,
						"program_id": strProp("Program UUID."),
						"limit":      intProp("Page size (default 50, max 100)."),
						"offset":     intProp("Pagination offset (default 0)."),
					},
					"required": []string{"program_id"},
				},
			},
		},
		{
			name:  toolGetProgramRun,
			write: false,
			definition: map[string]any{
				"name":        toolGetProgramRun,
				"description": "Read the persisted status, bounded redacted stdout/stderr, and integer or null exitcode of a program run.",
				"annotations": readAnnotations,
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"workspace": wsProp,
						"run_id":    strProp("Program run UUID."),
					},
					"required": []string{"run_id"},
				},
			},
		},
		{
			name:  toolCancelProgramRun,
			write: true,
			definition: map[string]any{
				"name":        toolCancelProgramRun,
				"description": "Cancel a queued, claimed, or running program run.",
				"annotations": writeAnnotations(true),
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"workspace": wsProp,
						"run_id":    strProp("Program run UUID."),
					},
					"required": []string{"run_id"},
				},
			},
		},
	}
}

func (s *Service) handleListPrograms(ctx context.Context, cc *callContext, ws workspaceSummary, args map[string]any) (any, error) {
	q := url.Values{}
	if name := strings.TrimSpace(stringArg(args, "name")); name != "" {
		q.Set("name", name)
	}
	if boolArg(args, "include_disabled", false) {
		q.Set("include_disabled", "true")
	}
	if limit := intArg(args, "limit", 0); limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if offset := intArg(args, "offset", 0); offset > 0 {
		q.Set("offset", strconv.Itoa(offset))
	}
	path := "/api/programs"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var resp map[string]any
	if err := s.invokeJSON(ctx, cc, http.MethodGet, path, ws.ID, nil, nil, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

func (s *Service) handleGetProgram(ctx context.Context, cc *callContext, ws workspaceSummary, args map[string]any) (any, error) {
	programID := strings.TrimSpace(stringArg(args, "program_id"))
	if programID == "" {
		return nil, fmt.Errorf("program_id is required")
	}
	path := "/api/programs/" + url.PathEscape(programID)
	if boolArg(args, "include_source", false) {
		path += "?include_source=true"
	}
	var resp map[string]any
	if err := s.invokeJSON(ctx, cc, http.MethodGet, path, ws.ID, nil, nil, &resp); err != nil {
		return nil, err
	}
	return map[string]any{"program": resp}, nil
}

func (s *Service) handleCreateProgram(ctx context.Context, cc *callContext, ws workspaceSummary, args map[string]any) (any, error) {
	name := strings.TrimSpace(stringArg(args, "name"))
	if name == "" {
		return nil, fmt.Errorf("name is required")
	}
	script := stringArg(args, "script")
	if strings.TrimSpace(script) == "" {
		return nil, fmt.Errorf("script is required")
	}
	body := map[string]any{
		"name":        name,
		"description": stringArg(args, "description"),
		"kind":        "bash",
		"script":      script,
	}
	var resp map[string]any
	if err := s.invokeJSON(ctx, cc, http.MethodPost, "/api/programs", ws.ID, body, nil, &resp); err != nil {
		return nil, err
	}
	return map[string]any{"program": resp}, nil
}

func (s *Service) handleUpdateProgram(ctx context.Context, cc *callContext, ws workspaceSummary, args map[string]any) (any, error) {
	programID := strings.TrimSpace(stringArg(args, "program_id"))
	if programID == "" {
		return nil, fmt.Errorf("program_id is required")
	}
	expRev := intArg(args, "expected_revision", 0)
	if expRev < 1 {
		return nil, fmt.Errorf("expected_revision must be >= 1")
	}
	body := map[string]any{
		"expected_revision": expRev,
	}
	if _, has := args["name"]; has {
		body["name"] = stringArg(args, "name")
	}
	if _, has := args["description"]; has {
		body["description"] = stringArg(args, "description")
	}
	if _, has := args["script"]; has {
		body["script"] = stringArg(args, "script")
	}
	var resp map[string]any
	if err := s.invokeJSON(ctx, cc, http.MethodPut, "/api/programs/"+url.PathEscape(programID), ws.ID, body, nil, &resp); err != nil {
		return nil, err
	}
	return map[string]any{"program": resp}, nil
}

func (s *Service) handleDisableProgram(ctx context.Context, cc *callContext, ws workspaceSummary, args map[string]any) (any, error) {
	programID := strings.TrimSpace(stringArg(args, "program_id"))
	if programID == "" {
		return nil, fmt.Errorf("program_id is required")
	}
	expRev := intArg(args, "expected_revision", 0)
	if expRev < 1 {
		return nil, fmt.Errorf("expected_revision must be >= 1")
	}
	var resp map[string]any
	if err := s.invokeJSON(ctx, cc, http.MethodPost, "/api/programs/"+url.PathEscape(programID)+"/disable", ws.ID, map[string]any{
		"expected_revision": expRev,
	}, nil, &resp); err != nil {
		return nil, err
	}
	return map[string]any{"program": resp}, nil
}

func (s *Service) handleRunProgram(ctx context.Context, cc *callContext, ws workspaceSummary, args map[string]any) (any, error) {
	programID := strings.TrimSpace(stringArg(args, "program_id"))
	if programID == "" {
		return nil, fmt.Errorf("program_id is required")
	}
	projectID := strings.TrimSpace(stringArg(args, "project_id"))
	if projectID == "" {
		return nil, fmt.Errorf("project_id is required")
	}
	body := map[string]any{
		"project_id": projectID,
	}
	if resID := strings.TrimSpace(stringArg(args, "project_resource_id")); resID != "" {
		body["project_resource_id"] = resID
	}
	idem := strings.TrimSpace(stringArg(args, "idempotency_key"))
	if idem == "" {
		return nil, fmt.Errorf("idempotency_key is required")
	}
	body["idempotency_key"] = idem
	headers := map[string]string{"Idempotency-Key": idem}
	var resp map[string]any
	if err := s.invokeJSON(ctx, cc, http.MethodPost, "/api/programs/"+url.PathEscape(programID)+"/runs", ws.ID, body, headers, &resp); err != nil {
		return nil, err
	}
	return map[string]any{"run": resp}, nil
}

func (s *Service) handleListProgramRuns(ctx context.Context, cc *callContext, ws workspaceSummary, args map[string]any) (any, error) {
	programID := strings.TrimSpace(stringArg(args, "program_id"))
	if programID == "" {
		return nil, fmt.Errorf("program_id is required")
	}
	q := url.Values{}
	if limit := intArg(args, "limit", 0); limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if offset := intArg(args, "offset", 0); offset > 0 {
		q.Set("offset", strconv.Itoa(offset))
	}
	path := "/api/programs/" + url.PathEscape(programID) + "/runs"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var resp map[string]any
	if err := s.invokeJSON(ctx, cc, http.MethodGet, path, ws.ID, nil, nil, &resp); err != nil {
		return nil, err
	}
	return resp, nil
}

func (s *Service) handleGetProgramRun(ctx context.Context, cc *callContext, ws workspaceSummary, args map[string]any) (any, error) {
	runID := strings.TrimSpace(stringArg(args, "run_id"))
	if runID == "" {
		return nil, fmt.Errorf("run_id is required")
	}
	var resp map[string]any
	if err := s.invokeJSON(ctx, cc, http.MethodGet, "/api/program-runs/"+url.PathEscape(runID), ws.ID, nil, nil, &resp); err != nil {
		return nil, err
	}
	return map[string]any{"run": resp}, nil
}

func (s *Service) handleCancelProgramRun(ctx context.Context, cc *callContext, ws workspaceSummary, args map[string]any) (any, error) {
	runID := strings.TrimSpace(stringArg(args, "run_id"))
	if runID == "" {
		return nil, fmt.Errorf("run_id is required")
	}
	var resp map[string]any
	if err := s.invokeJSON(ctx, cc, http.MethodPost, "/api/program-runs/"+url.PathEscape(runID)+"/cancel", ws.ID, map[string]any{}, nil, &resp); err != nil {
		return nil, err
	}
	return map[string]any{"run": resp}, nil
}
