package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
)

var programCmd = &cobra.Command{
	Use:   "program",
	Short: "Manage reusable Bash programs and execute runs",
}

var programListCmd = &cobra.Command{
	Use:   "list",
	Short: "List programs in the workspace",
	RunE:  runProgramList,
}

var programGetCmd = &cobra.Command{
	Use:   "get <id>",
	Short: "Get program details",
	Args:  exactArgs(1),
	RunE:  runProgramGet,
}

var programCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a new Bash program from a file or stdin",
	RunE:  runProgramCreate,
}

var programUpdateCmd = &cobra.Command{
	Use:   "update <id>",
	Short: "Update a program's metadata or Bash script",
	Args:  exactArgs(1),
	RunE:  runProgramUpdate,
}

var programDisableCmd = &cobra.Command{
	Use:   "disable <id>",
	Short: "Disable a program so new runs are rejected",
	Args:  exactArgs(1),
	RunE:  runProgramDisable,
}

var programRunCmd = &cobra.Command{
	Use:   "run <id>",
	Short: "Execute a program manually against a project's local directory",
	Args:  exactArgs(1),
	RunE:  runProgramRun,
}

var programRunsCmd = &cobra.Command{
	Use:   "runs <id>",
	Short: "List runs for a program",
	Args:  exactArgs(1),
	RunE:  runProgramRuns,
}

var programResultCmd = &cobra.Command{
	Use:   "result <run-id>",
	Short: "Get status and captured result of a program run",
	Args:  exactArgs(1),
	RunE:  runProgramResult,
}

var programCancelCmd = &cobra.Command{
	Use:   "cancel <run-id>",
	Short: "Cancel a queued, claimed, or running program run",
	Args:  exactArgs(1),
	RunE:  runProgramCancel,
}

func init() {
	programCmd.AddCommand(programListCmd)
	programCmd.AddCommand(programGetCmd)
	programCmd.AddCommand(programCreateCmd)
	programCmd.AddCommand(programUpdateCmd)
	programCmd.AddCommand(programDisableCmd)
	programCmd.AddCommand(programRunCmd)
	programCmd.AddCommand(programRunsCmd)
	programCmd.AddCommand(programResultCmd)
	programCmd.AddCommand(programCancelCmd)

	// list
	programListCmd.Flags().Bool("include-disabled", false, "Include disabled programs")
	programListCmd.Flags().String("name", "", "Filter programs by name substring")
	programListCmd.Flags().Int("limit", 50, "Maximum programs to return")
	programListCmd.Flags().Int("offset", 0, "Pagination offset")
	programListCmd.Flags().String("output", "table", "Output format: table or json")
	programListCmd.Flags().Bool("full-id", false, "Show full UUIDs in table output")

	// get
	programGetCmd.Flags().Bool("include-source", false, "Include script source (program managers only)")
	programGetCmd.Flags().String("output", "json", "Output format: table or json")

	// create
	programCreateCmd.Flags().String("name", "", "Workspace-unique program name (required)")
	programCreateCmd.Flags().String("description", "", "Optional program description")
	programCreateCmd.Flags().String("file", "", "Read Bash script from UTF-8 file path")
	programCreateCmd.Flags().Bool("stdin", false, "Read Bash script from stdin")
	programCreateCmd.Flags().String("output", "json", "Output format: table or json")

	// update
	programUpdateCmd.Flags().Int32("expected-revision", 0, "Current program revision for optimistic concurrency (required)")
	programUpdateCmd.Flags().String("name", "", "Updated program name")
	programUpdateCmd.Flags().String("description", "", "Updated program description")
	programUpdateCmd.Flags().String("file", "", "Read replacement Bash script from UTF-8 file path")
	programUpdateCmd.Flags().Bool("stdin", false, "Read replacement Bash script from stdin")
	programUpdateCmd.Flags().String("output", "json", "Output format: table or json")

	// disable
	programDisableCmd.Flags().Int32("expected-revision", 0, "Current program revision (required)")
	programDisableCmd.Flags().String("output", "json", "Output format: table or json")

	// run
	programRunCmd.Flags().String("project-id", "", "Target project UUID (required)")
	programRunCmd.Flags().String("project-resource-id", "", "Optional target local_directory project resource UUID")
	programRunCmd.Flags().String("idempotency-key", "", "Caller-stable idempotency key so a repeated request returns the original run (required)")
	programRunCmd.Flags().String("output", "json", "Output format: table or json")

	// runs
	programRunsCmd.Flags().Int("limit", 50, "Maximum runs to return")
	programRunsCmd.Flags().Int("offset", 0, "Pagination offset")
	programRunsCmd.Flags().String("output", "table", "Output format: table or json")
	programRunsCmd.Flags().Bool("full-id", false, "Show full UUIDs in table output")

	// result
	programResultCmd.Flags().String("output", "json", "Output format: table or json")

	// cancel
	programCancelCmd.Flags().String("output", "json", "Output format: table or json")
}

func readProgramScriptInput(cmd *cobra.Command, required bool) (*string, error) {
	filePath, _ := cmd.Flags().GetString("file")
	useStdin, _ := cmd.Flags().GetBool("stdin")
	filePath = strings.TrimSpace(filePath)

	if filePath != "" && useStdin {
		return nil, errors.New("specify only one of --file or --stdin")
	}
	if filePath == "" && !useStdin {
		if required {
			return nil, errors.New("script source is required: pass --file <path> or --stdin")
		}
		return nil, nil
	}

	var data []byte
	var err error
	if useStdin {
		data, err = io.ReadAll(io.LimitReader(cmd.InOrStdin(), 128<<10))
	} else {
		data, err = os.ReadFile(filePath)
	}
	if err != nil {
		return nil, fmt.Errorf("read script: %w", err)
	}
	// Reject before serializing: JSON encoding would otherwise replace invalid
	// bytes and let corrupt source reach the server as valid text.
	if !utf8.Valid(data) {
		return nil, errors.New("script must be valid UTF-8")
	}
	s := string(data)
	return &s, nil
}

func extractProgramRunExitCode(m map[string]any) any {
	if res, ok := m["result"].(map[string]any); ok {
		return res["exitcode"]
	}
	return m["exitcode"]
}

func formatProgramExitCode(v any) string {
	if v == nil {
		return "null"
	}
	switch n := v.(type) {
	case float64:
		return strconv.Itoa(int(n))
	case int:
		return strconv.Itoa(n)
	case int32:
		return strconv.Itoa(int(n))
	case json.Number:
		return n.String()
	default:
		return fmt.Sprintf("%v", v)
	}
}

func runProgramList(cmd *cobra.Command, _ []string) error {
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	if _, err := requireWorkspaceID(cmd); err != nil {
		return err
	}

	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	q := url.Values{}
	if inc, _ := cmd.Flags().GetBool("include-disabled"); inc {
		q.Set("include_disabled", "true")
	}
	if name, _ := cmd.Flags().GetString("name"); strings.TrimSpace(name) != "" {
		q.Set("name", strings.TrimSpace(name))
	}
	if limit, _ := cmd.Flags().GetInt("limit"); limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if offset, _ := cmd.Flags().GetInt("offset"); offset > 0 {
		q.Set("offset", strconv.Itoa(offset))
	}
	path := "/api/programs"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}

	var resp map[string]any
	if err := client.GetJSON(ctx, path, &resp); err != nil {
		return fmt.Errorf("list programs: %w", err)
	}
	output, _ := cmd.Flags().GetString("output")
	if output == "json" {
		return cli.PrintJSON(cmd.OutOrStdout(), resp)
	}

	fullID, _ := cmd.Flags().GetBool("full-id")
	items, _ := resp["programs"].([]any)
	headers := []string{"ID", "NAME", "KIND", "VERSION", "REVISION", "STATUS"}
	rows := make([][]string, 0, len(items))
	for _, raw := range items {
		m, _ := raw.(map[string]any)
		status := "enabled"
		if m["disabled_at"] != nil {
			status = "disabled"
		}
		rows = append(rows, []string{
			displayID(strVal(m, "id"), fullID),
			strVal(m, "name"),
			strVal(m, "kind"),
			formatProgramExitCode(m["current_version"]),
			formatProgramExitCode(m["revision"]),
			status,
		})
	}
	cli.PrintTable(cmd.OutOrStdout(), headers, rows)
	return nil
}

func runProgramGet(cmd *cobra.Command, args []string) error {
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	if _, err := requireWorkspaceID(cmd); err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	path := "/api/programs/" + url.PathEscape(args[0])
	if includeSource, _ := cmd.Flags().GetBool("include-source"); includeSource {
		path += "?include_source=true"
	}
	var resp map[string]any
	if err := client.GetJSON(ctx, path, &resp); err != nil {
		return fmt.Errorf("get program: %w", err)
	}
	output, _ := cmd.Flags().GetString("output")
	if output == "json" {
		return cli.PrintJSON(cmd.OutOrStdout(), resp)
	}
	status := "enabled"
	if resp["disabled_at"] != nil {
		status = "disabled"
	}
	cli.PrintTable(cmd.OutOrStdout(),
		[]string{"ID", "NAME", "KIND", "VERSION", "REVISION", "STATUS", "SHA256"},
		[][]string{{
			strVal(resp, "id"),
			strVal(resp, "name"),
			strVal(resp, "kind"),
			formatProgramExitCode(resp["current_version"]),
			formatProgramExitCode(resp["revision"]),
			status,
			strVal(resp, "source_sha256"),
		}},
	)
	return nil
}

func runProgramCreate(cmd *cobra.Command, _ []string) error {
	name, _ := cmd.Flags().GetString("name")
	if strings.TrimSpace(name) == "" {
		return errors.New("--name is required")
	}
	script, err := readProgramScriptInput(cmd, true)
	if err != nil {
		return err
	}
	desc, _ := cmd.Flags().GetString("description")

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	if _, err := requireWorkspaceID(cmd); err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	reqBody := map[string]any{
		"name":        name,
		"description": desc,
		"kind":        "bash",
		"script":      *script,
	}
	var resp map[string]any
	if err := client.PostJSON(ctx, "/api/programs", reqBody, &resp); err != nil {
		return fmt.Errorf("create program: %w", err)
	}
	output, _ := cmd.Flags().GetString("output")
	if output == "json" {
		return cli.PrintJSON(cmd.OutOrStdout(), resp)
	}
	cli.PrintTable(cmd.OutOrStdout(),
		[]string{"ID", "NAME", "VERSION", "REVISION"},
		[][]string{{
			strVal(resp, "id"),
			strVal(resp, "name"),
			formatProgramExitCode(resp["current_version"]),
			formatProgramExitCode(resp["revision"]),
		}},
	)
	return nil
}

func runProgramUpdate(cmd *cobra.Command, args []string) error {
	expRev, _ := cmd.Flags().GetInt32("expected-revision")
	if expRev < 1 {
		return errors.New("--expected-revision must be >= 1")
	}
	script, err := readProgramScriptInput(cmd, false)
	if err != nil {
		return err
	}
	reqBody := map[string]any{
		"expected_revision": expRev,
	}
	if cmd.Flags().Changed("name") {
		name, _ := cmd.Flags().GetString("name")
		reqBody["name"] = name
	}
	if cmd.Flags().Changed("description") {
		desc, _ := cmd.Flags().GetString("description")
		reqBody["description"] = desc
	}
	if script != nil {
		reqBody["script"] = *script
	}

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	if _, err := requireWorkspaceID(cmd); err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	var resp map[string]any
	if err := client.PutJSON(ctx, "/api/programs/"+url.PathEscape(args[0]), reqBody, &resp); err != nil {
		return fmt.Errorf("update program: %w", err)
	}
	output, _ := cmd.Flags().GetString("output")
	if output == "json" {
		return cli.PrintJSON(cmd.OutOrStdout(), resp)
	}
	cli.PrintTable(cmd.OutOrStdout(),
		[]string{"ID", "NAME", "VERSION", "REVISION"},
		[][]string{{
			strVal(resp, "id"),
			strVal(resp, "name"),
			formatProgramExitCode(resp["current_version"]),
			formatProgramExitCode(resp["revision"]),
		}},
	)
	return nil
}

func runProgramDisable(cmd *cobra.Command, args []string) error {
	expRev, _ := cmd.Flags().GetInt32("expected-revision")
	if expRev < 1 {
		return errors.New("--expected-revision must be >= 1")
	}

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	if _, err := requireWorkspaceID(cmd); err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	var resp map[string]any
	if err := client.PostJSON(ctx, "/api/programs/"+url.PathEscape(args[0])+"/disable", map[string]any{
		"expected_revision": expRev,
	}, &resp); err != nil {
		return fmt.Errorf("disable program: %w", err)
	}
	output, _ := cmd.Flags().GetString("output")
	if output == "json" {
		return cli.PrintJSON(cmd.OutOrStdout(), resp)
	}
	cli.PrintTable(cmd.OutOrStdout(),
		[]string{"ID", "NAME", "REVISION", "DISABLED_AT"},
		[][]string{{
			strVal(resp, "id"),
			strVal(resp, "name"),
			formatProgramExitCode(resp["revision"]),
			strVal(resp, "disabled_at"),
		}},
	)
	return nil
}

func runProgramRun(cmd *cobra.Command, args []string) error {
	projectID, _ := cmd.Flags().GetString("project-id")
	if strings.TrimSpace(projectID) == "" {
		return errors.New("--project-id is required")
	}
	resourceID, _ := cmd.Flags().GetString("project-resource-id")
	idemKey, _ := cmd.Flags().GetString("idempotency-key")
	if strings.TrimSpace(idemKey) == "" {
		return errors.New("--idempotency-key is required so a repeated request returns the original run")
	}

	reqBody := map[string]any{
		"project_id":      strings.TrimSpace(projectID),
		"idempotency_key": strings.TrimSpace(idemKey),
	}
	if strings.TrimSpace(resourceID) != "" {
		reqBody["project_resource_id"] = strings.TrimSpace(resourceID)
	}

	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	if _, err := requireWorkspaceID(cmd); err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	var resp map[string]any
	if err := client.PostJSON(ctx, "/api/programs/"+url.PathEscape(args[0])+"/runs", reqBody, &resp); err != nil {
		return fmt.Errorf("run program: %w", err)
	}
	output, _ := cmd.Flags().GetString("output")
	if output == "json" {
		return cli.PrintJSON(cmd.OutOrStdout(), resp)
	}
	cli.PrintTable(cmd.OutOrStdout(),
		[]string{"RUN_ID", "PROGRAM_ID", "VERSION", "STATE", "EXITCODE"},
		[][]string{{
			strVal(resp, "id"),
			strVal(resp, "program_id"),
			formatProgramExitCode(resp["program_version"]),
			strVal(resp, "state"),
			formatProgramExitCode(extractProgramRunExitCode(resp)),
		}},
	)
	return nil
}

func runProgramRuns(cmd *cobra.Command, args []string) error {
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	if _, err := requireWorkspaceID(cmd); err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	q := url.Values{}
	if limit, _ := cmd.Flags().GetInt("limit"); limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if offset, _ := cmd.Flags().GetInt("offset"); offset > 0 {
		q.Set("offset", strconv.Itoa(offset))
	}
	path := "/api/programs/" + url.PathEscape(args[0]) + "/runs"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}

	var resp map[string]any
	if err := client.GetJSON(ctx, path, &resp); err != nil {
		return fmt.Errorf("list program runs: %w", err)
	}
	output, _ := cmd.Flags().GetString("output")
	if output == "json" {
		return cli.PrintJSON(cmd.OutOrStdout(), resp)
	}

	fullID, _ := cmd.Flags().GetBool("full-id")
	items, _ := resp["runs"].([]any)
	headers := []string{"RUN_ID", "VERSION", "STATE", "EXITCODE", "ORIGIN", "CREATED_AT"}
	rows := make([][]string, 0, len(items))
	for _, raw := range items {
		m, _ := raw.(map[string]any)
		rows = append(rows, []string{
			displayID(strVal(m, "id"), fullID),
			formatProgramExitCode(m["program_version"]),
			strVal(m, "state"),
			formatProgramExitCode(extractProgramRunExitCode(m)),
			strVal(m, "source_kind"),
			strVal(m, "created_at"),
		})
	}
	cli.PrintTable(cmd.OutOrStdout(), headers, rows)
	return nil
}

func runProgramResult(cmd *cobra.Command, args []string) error {
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	if _, err := requireWorkspaceID(cmd); err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	var resp map[string]any
	if err := client.GetJSON(ctx, "/api/program-runs/"+url.PathEscape(args[0]), &resp); err != nil {
		return fmt.Errorf("get program run: %w", err)
	}
	output, _ := cmd.Flags().GetString("output")
	if output == "json" {
		return cli.PrintJSON(cmd.OutOrStdout(), resp)
	}
	cli.PrintTable(cmd.OutOrStdout(),
		[]string{"RUN_ID", "STATE", "EXITCODE", "REASON", "STDOUT_TRUNC", "STDERR_TRUNC"},
		[][]string{{
			strVal(resp, "id"),
			strVal(resp, "state"),
			formatProgramExitCode(extractProgramRunExitCode(resp)),
			strVal(resp, "reason"),
			fmt.Sprintf("%v", resp["stdout_truncated"]),
			fmt.Sprintf("%v", resp["stderr_truncated"]),
		}},
	)
	return nil
}

func runProgramCancel(cmd *cobra.Command, args []string) error {
	client, err := newAPIClient(cmd)
	if err != nil {
		return err
	}
	if _, err := requireWorkspaceID(cmd); err != nil {
		return err
	}
	ctx, cancel := cli.APIContext(context.Background())
	defer cancel()

	var resp map[string]any
	if err := client.PostJSON(ctx, "/api/program-runs/"+url.PathEscape(args[0])+"/cancel", map[string]any{}, &resp); err != nil {
		return fmt.Errorf("cancel program run: %w", err)
	}
	output, _ := cmd.Flags().GetString("output")
	if output == "json" {
		return cli.PrintJSON(cmd.OutOrStdout(), resp)
	}
	cli.PrintTable(cmd.OutOrStdout(),
		[]string{"RUN_ID", "STATE", "EXITCODE", "REASON"},
		[][]string{{
			strVal(resp, "id"),
			strVal(resp, "state"),
			formatProgramExitCode(extractProgramRunExitCode(resp)),
			strVal(resp, "reason"),
		}},
	)
	return nil
}
