package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// TestProgramWorkflowEntryMigrationsUpgradeReversalAndUniqueness verifies the
// entry table, its lookup and pending indexes, upgrade, guarded reversal and
// the one-current-entry-per-step uniqueness rule on disposable data.
func TestProgramWorkflowEntryMigrationsUpgradeReversalAndUniqueness(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		t.Skip("integration test requires Postgres at DATABASE_URL")
	}

	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect to Postgres: %v", err)
	}
	t.Cleanup(pool.Close)

	// 1. Clean install: the table and both concurrent indexes are present and valid.
	for _, idx := range []string{"uq_program_workflow_entry_current", "idx_program_workflow_entry_pending"} {
		var isValid bool
		err := pool.QueryRow(ctx, `
			SELECT i.indisvalid
			FROM pg_class c
			JOIN pg_index i ON i.indexrelid = c.oid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND c.relname = $1
		`, idx).Scan(&isValid)
		if err != nil || !isValid {
			t.Fatalf("expected valid index %s, err=%v valid=%v", idx, err, isValid)
		}
	}

	// 2. Isolated schema: upgrade, uniqueness, scoped uniqueness and reversal.
	schema := "program_workflow_entry_mig_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quotedSchema := pgx.Identifier{schema}.Sanitize()
	if _, err := pool.Exec(ctx, "CREATE SCHEMA "+quotedSchema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DROP SCHEMA "+quotedSchema+" CASCADE")
	})

	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire conn: %v", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT set_config('search_path', $1, false)`, schema); err != nil {
		t.Fatalf("set search_path: %v", err)
	}

	migDir := filepath.Join("..", "..", "migrations")
	applyFile := func(name string) error {
		raw, err := os.ReadFile(filepath.Join(migDir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		_, err = conn.Exec(ctx, string(raw))
		return err
	}

	upFiles := []string{
		"849_program_workflow_entry.up.sql",
		"850_program_workflow_entry_current_idx.up.sql",
		"851_program_workflow_entry_pending_idx.up.sql",
	}
	downFiles := []string{
		"851_program_workflow_entry_pending_idx.down.sql",
		"850_program_workflow_entry_current_idx.down.sql",
		"849_program_workflow_entry.down.sql",
	}
	for _, f := range upFiles {
		if err := applyFile(f); err != nil {
			t.Fatalf("apply up %s: %v", f, err)
		}
	}

	wsID := uuid.New()
	otherWsID := uuid.New()
	issueID := uuid.New()
	programID := uuid.New()
	workflowID := uuid.New()
	runID := uuid.New()

	insertEntry := func(id uuid.UUID, workspace uuid.UUID, statusKey, state, outcome string) error {
		_, err := conn.Exec(ctx, `
			INSERT INTO program_workflow_entry (
				id, workspace_id, issue_id, workflow_id, status_key, program_id,
				next_status_key, back_status_key, state, outcome
			) VALUES ($1, $2, $3, $4, $5, $6, 'code_review', 'backlog', $7, $8)
		`, id, workspace, issueID, workflowID, statusKey, programID, state, outcome)
		return err
	}

	currentID := uuid.New()
	if err := insertEntry(currentID, wsID, "implement", "current", "awaiting"); err != nil {
		t.Fatalf("insert current entry: %v", err)
	}
	// A second current entry for the same issue and step must be refused.
	if err := insertEntry(uuid.New(), wsID, "implement", "current", "awaiting"); err == nil {
		t.Fatal("expected a unique violation on a second current entry for the same step")
	}
	// A different step and a different workspace are unaffected.
	if err := insertEntry(uuid.New(), wsID, "code_review", "current", "awaiting"); err != nil {
		t.Fatalf("insert entry for another step: %v", err)
	}
	if err := insertEntry(uuid.New(), otherWsID, "implement", "current", "awaiting"); err != nil {
		t.Fatalf("insert entry for another workspace: %v", err)
	}
	// Stale entries never collide with a new current one for the same step.
	if err := insertEntry(uuid.New(), wsID, "implement", "stale", "failed"); err != nil {
		t.Fatalf("insert stale entry: %v", err)
	}

	// The state and outcome vocabularies are closed.
	for _, bad := range []struct{ state, outcome string }{
		{"current", "unknown"},
		{"unknown", "awaiting"},
	} {
		if _, err := conn.Exec(ctx, `
			INSERT INTO program_workflow_entry (
				id, workspace_id, issue_id, workflow_id, status_key, program_id, state, outcome
			) VALUES (gen_random_uuid(), $1, $2, $3, 'implement', $4, $5, $6)
		`, wsID, issueID, workflowID, programID, bad.state, bad.outcome); err == nil {
			t.Fatalf("expected a check violation for state=%q outcome=%q", bad.state, bad.outcome)
		}
	}

	// A blocked entry admits no run; an admitted one pins its version.
	if _, err := conn.Exec(ctx, `
		UPDATE program_workflow_entry SET run_id = $2, program_version = $3 WHERE id = $1
	`, currentID, runID, int64(3)); err != nil {
		t.Fatalf("pin run and version: %v", err)
	}
	var pinnedVersion int64
	if err := conn.QueryRow(ctx, `SELECT program_version FROM program_workflow_entry WHERE id = $1`, currentID).Scan(&pinnedVersion); err != nil || pinnedVersion != 3 {
		t.Fatalf("pinned version = %d, err=%v; want 3", pinnedVersion, err)
	}
	if _, err := conn.Exec(ctx, `
		UPDATE program_workflow_entry SET program_version = 0 WHERE id = $1
	`, currentID); err == nil {
		t.Fatal("expected a check violation for a version below 1")
	}

	// Scoped cleanup: deleting one workspace's leaf data removes that
	// workspace's entries and leaves another workspace's alone.
	queries := db.New(pool)
	if _, err := pool.Exec(ctx, `SET search_path TO public`); err != nil {
		t.Fatalf("reset search_path: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO program_workflow_entry (id, workspace_id, issue_id, workflow_id, status_key, program_id, state, outcome)
		VALUES (gen_random_uuid(), $1, $2, $3, 'implement', $4, 'current', 'awaiting')
	`, wsID, issueID, workflowID, programID); err != nil {
		t.Fatalf("insert public entry: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO program_workflow_entry (id, workspace_id, issue_id, workflow_id, status_key, program_id, state, outcome)
		VALUES (gen_random_uuid(), $1, $2, $3, 'implement', $4, 'current', 'awaiting')
	`, otherWsID, issueID, workflowID, programID); err != nil {
		t.Fatalf("insert other workspace entry: %v", err)
	}
	if err := queries.DeleteWorkspaceLeafData(ctx, pgtype.UUID{Bytes: wsID, Valid: true}); err != nil {
		t.Fatalf("delete workspace leaf data: %v", err)
	}
	var remaining int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM program_workflow_entry WHERE workspace_id = $1`, wsID).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("entries left for the deleted workspace: count=%d err=%v", remaining, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM program_workflow_entry WHERE workspace_id = $1`, otherWsID).Scan(&remaining); err != nil || remaining != 1 {
		t.Fatalf("another workspace's entries were removed: count=%d err=%v", remaining, err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM program_workflow_entry WHERE workspace_id = $1`, otherWsID); err != nil {
		t.Fatalf("clean up other workspace entries: %v", err)
	}

	// Reversal drops the indexes and the table, and re-applying restores them.
	for _, f := range downFiles {
		if err := applyFile(f); err != nil {
			t.Fatalf("apply down %s: %v", f, err)
		}
	}
	var tableCount int
	if err := conn.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables WHERE table_schema = $1 AND table_name = 'program_workflow_entry'
	`, schema).Scan(&tableCount); err != nil || tableCount != 0 {
		t.Fatalf("entry table after reversal: count=%d err=%v", tableCount, err)
	}
	// A repeated reversal is guarded.
	for _, f := range downFiles {
		if err := applyFile(f); err != nil {
			t.Fatalf("re-apply down %s: %v", f, err)
		}
	}
	for _, f := range upFiles {
		if err := applyFile(f); err != nil {
			t.Fatalf("re-apply up %s: %v", f, err)
		}
	}
	if err := insertEntry(uuid.New(), wsID, "implement", "current", "awaiting"); err != nil {
		t.Fatalf("insert entry after re-apply: %v", err)
	}
}
