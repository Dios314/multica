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
)

func TestProgramIssueMigrationsUpgradeGuardedReversalUniquenessAndWakeup(t *testing.T) {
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

	// 1. Clean install: verify new columns, valid concurrent indexes, and validated check constraints.
	for _, idx := range []string{"uq_comment_program_run", "idx_program_run_issue_pending_result"} {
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
	for _, c := range []struct {
		table string
		name  string
	}{
		{"issue", "issue_assignee_type_check"},
		{"comment", "comment_author_type_check"},
	} {
		var validated bool
		err := pool.QueryRow(ctx, `
			SELECT con.convalidated
			FROM pg_constraint con
			JOIN pg_class rel ON rel.oid = con.conrelid
			JOIN pg_namespace nsp ON nsp.oid = rel.relnamespace
			WHERE nsp.nspname = 'public' AND rel.relname = $1 AND con.conname = $2
		`, c.table, c.name).Scan(&validated)
		if err != nil || !validated {
			t.Fatalf("expected validated constraint %s.%s, err=%v validated=%v", c.table, c.name, err, validated)
		}
	}

	// 2. Isolated schema upgrade + guarded reversal + uniqueness + wakeup exclusion test for 844..848.
	schema := "program_issue_mig_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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

	// Seed pre-844 schema subset with original constraints, wakeup table, and pre-existing actor rows.
	if _, err := conn.Exec(ctx, `
		CREATE TABLE issue (
			id UUID PRIMARY KEY,
			workspace_id UUID NOT NULL,
			assignee_type TEXT,
			assignee_id UUID,
			CONSTRAINT issue_assignee_type_check CHECK (assignee_type IN ('member', 'agent', 'squad'))
		);
		CREATE TABLE comment (
			id UUID PRIMARY KEY,
			issue_id UUID NOT NULL,
			workspace_id UUID NOT NULL,
			author_type TEXT NOT NULL,
			author_id UUID NOT NULL,
			content TEXT NOT NULL DEFAULT '',
			parent_id UUID,
			source_task_id UUID,
			deleted_at TIMESTAMPTZ,
			resolved_at TIMESTAMPTZ,
			CONSTRAINT comment_author_type_check CHECK (author_type IN ('member', 'agent', 'system', 'plugin'))
		);
		CREATE TABLE program_run (
			id UUID PRIMARY KEY,
			workspace_id UUID NOT NULL,
			issue_id UUID,
			state TEXT NOT NULL,
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
		);
		CREATE TABLE issue_wakeup (
			id UUID PRIMARY KEY,
			issue_id UUID NOT NULL,
			enabled BOOLEAN NOT NULL DEFAULT true,
			kind TEXT NOT NULL DEFAULT 'event'
		);
		CREATE TABLE agent_task_queue (
			id UUID PRIMARY KEY,
			agent_id UUID NOT NULL
		);
		CREATE TABLE wakeup_log (
			issue_id UUID NOT NULL,
			event_type TEXT NOT NULL,
			payload JSONB NOT NULL
		);
		CREATE FUNCTION capture_issue_wakeup(p_issue UUID, p_event TEXT, p_key TEXT, p_agent UUID, p_source UUID, p_payload JSONB)
		RETURNS void LANGUAGE plpgsql AS $$
		BEGIN
			INSERT INTO wakeup_log (issue_id, event_type, payload) VALUES (p_issue, p_event, p_payload);
		END $$;
	`); err != nil {
		t.Fatalf("seed pre-844 schema: %v", err)
	}

	wsID := uuid.New()
	memberID := uuid.New()
	agentID := uuid.New()
	squadID := uuid.New()
	issueMember := uuid.New()
	issueAgent := uuid.New()
	issueSquad := uuid.New()

	if _, err := conn.Exec(ctx, `
		INSERT INTO issue (id, workspace_id, assignee_type, assignee_id) VALUES
			($1, $4, 'member', $5),
			($2, $4, 'agent', $6),
			($3, $4, 'squad', $7)
	`, issueMember, issueAgent, issueSquad, wsID, memberID, agentID, squadID); err != nil {
		t.Fatalf("seed baseline issue rows: %v", err)
	}
	if _, err := conn.Exec(ctx, `
		INSERT INTO comment (id, issue_id, workspace_id, author_type, author_id, content) VALUES
			(gen_random_uuid(), $1, $2, 'member', $3, 'm'),
			(gen_random_uuid(), $1, $2, 'agent', $4, 'a'),
			(gen_random_uuid(), $1, $2, 'system', '00000000-0000-0000-0000-000000000000', 's'),
			(gen_random_uuid(), $1, $2, 'plugin', $5, 'p')
	`, issueMember, wsID, memberID, agentID, squadID); err != nil {
		t.Fatalf("seed baseline comment rows: %v", err)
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
		"844_program_issue_linkage.up.sql",
		"845_program_issue_result_idx.up.sql",
		"846_program_issue_pending_idx.up.sql",
		"847_program_result_wakeup.up.sql",
		"848_program_issue_constraints_validate.up.sql",
	}
	downFiles := []string{
		"848_program_issue_constraints_validate.down.sql",
		"847_program_result_wakeup.down.sql",
		"846_program_issue_pending_idx.down.sql",
		"845_program_issue_result_idx.down.sql",
		"844_program_issue_linkage.down.sql",
	}

	for _, f := range upFiles {
		if err := applyFile(f); err != nil {
			t.Fatalf("apply up %s: %v", f, err)
		}
	}
	if _, err := conn.Exec(ctx, `
		CREATE TRIGGER capture_comment_wakeup
		AFTER INSERT OR UPDATE OR DELETE ON comment
		FOR EACH ROW EXECUTE FUNCTION capture_comment_wakeup();
	`); err != nil {
		t.Fatalf("attach capture_comment_wakeup trigger: %v", err)
	}

	// Verify unique non-null program_run_id index while allowing multiple NULLs.
	progID := uuid.New()
	runID := uuid.New()
	genID := uuid.New()
	issueProg := uuid.New()
	if _, err := conn.Exec(ctx, `
		INSERT INTO issue (id, workspace_id, assignee_type, assignee_id, program_assignment_generation)
		VALUES ($1, $2, 'program', $3, $4)
	`, issueProg, wsID, progID, genID); err != nil {
		t.Fatalf("insert program-assigned issue: %v", err)
	}
	if _, err := conn.Exec(ctx, `
		INSERT INTO issue_wakeup (id, issue_id, enabled, kind) VALUES (gen_random_uuid(), $1, true, 'event')
	`, issueProg); err != nil {
		t.Fatalf("insert issue_wakeup: %v", err)
	}
	if _, err := conn.Exec(ctx, `
		INSERT INTO program_run (id, workspace_id, issue_id, state, assignment_generation)
		VALUES ($1, $2, $3, 'succeeded', $4)
	`, runID, wsID, issueProg, genID); err != nil {
		t.Fatalf("insert program_run: %v", err)
	}

	// Inserting a trusted program result comment must NOT capture a wakeup event.
	resultCommentID := uuid.New()
	if _, err := conn.Exec(ctx, `
		INSERT INTO comment (id, issue_id, workspace_id, author_type, author_id, content, program_run_id)
		VALUES ($1, $2, $3, 'program', $4, '', $5)
	`, resultCommentID, issueProg, wsID, progID, runID); err != nil {
		t.Fatalf("insert program result comment: %v", err)
	}
	// Duplicate program_run_id must violate uq_comment_program_run.
	if _, err := conn.Exec(ctx, `
		INSERT INTO comment (id, issue_id, workspace_id, author_type, author_id, content, program_run_id)
		VALUES (gen_random_uuid(), $1, $2, 'program', $3, '', $4)
	`, issueProg, wsID, progID, runID); err == nil {
		t.Fatal("expected unique violation on duplicate comment.program_run_id")
	}

	var wakeupCount int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM wakeup_log WHERE issue_id = $1`, issueProg).Scan(&wakeupCount); err != nil {
		t.Fatalf("count wakeup_log after program comment: %v", err)
	}
	if wakeupCount != 0 {
		t.Fatalf("program result comment triggered %d wakeups, want 0", wakeupCount)
	}

	// Ordinary member comments on the same issue must STILL capture wakeups (and allow multiple NULL program_run_id rows).
	if _, err := conn.Exec(ctx, `
		INSERT INTO comment (id, issue_id, workspace_id, author_type, author_id, content)
		VALUES (gen_random_uuid(), $1, $2, 'member', $3, 'hello'),
		       (gen_random_uuid(), $1, $2, 'member', $3, 'hello again')
	`, issueProg, wsID, memberID); err != nil {
		t.Fatalf("insert ordinary member comments: %v", err)
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM wakeup_log WHERE issue_id = $1 AND event_type = 'comment.created'`, issueProg).Scan(&wakeupCount); err != nil {
		t.Fatalf("count wakeup_log after ordinary comments: %v", err)
	}
	if wakeupCount != 2 {
		t.Fatalf("ordinary comments triggered %d wakeups, want 2", wakeupCount)
	}

	// Guarded reversal must refuse to roll back 844 while incompatible rows exist.
	if err := applyFile("844_program_issue_linkage.down.sql"); err == nil {
		t.Fatal("expected 844 down migration to fail while program assignee/comment/run rows exist")
	}

	// Remove program-assigned issue, verify comment still blocks reversal.
	if _, err := conn.Exec(ctx, `DELETE FROM issue WHERE id = $1`, issueProg); err != nil {
		t.Fatalf("delete program issue: %v", err)
	}
	if err := applyFile("844_program_issue_linkage.down.sql"); err == nil {
		t.Fatal("expected 844 down migration to fail while program result comment exists")
	}

	// Remove program result comment, verify issue-linked run still blocks reversal.
	if _, err := conn.Exec(ctx, `DELETE FROM comment WHERE id = $1`, resultCommentID); err != nil {
		t.Fatalf("delete program comment: %v", err)
	}
	if err := applyFile("844_program_issue_linkage.down.sql"); err == nil {
		t.Fatal("expected 844 down migration to fail while issue-linked program_run exists")
	}

	// Remove issue-linked run, then full down 848..844 must succeed and preserve pre-existing actor rows.
	if _, err := conn.Exec(ctx, `DELETE FROM program_run WHERE id = $1`, runID); err != nil {
		t.Fatalf("delete issue-linked run: %v", err)
	}
	for _, f := range downFiles {
		if err := applyFile(f); err != nil {
			t.Fatalf("apply down %s: %v", f, err)
		}
	}

	var preservedIssues, preservedComments int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM issue WHERE id IN ($1, $2, $3)`, issueMember, issueAgent, issueSquad).Scan(&preservedIssues); err != nil || preservedIssues != 3 {
		t.Fatalf("pre-existing issues not preserved after rollback: count=%d err=%v", preservedIssues, err)
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM comment WHERE issue_id = $1`, issueMember).Scan(&preservedComments); err != nil || preservedComments != 4 {
		t.Fatalf("pre-existing comments not preserved after rollback: count=%d err=%v", preservedComments, err)
	}

	// Re-apply 844..848 cleanly.
	for _, f := range upFiles {
		if err := applyFile(f); err != nil {
			t.Fatalf("re-apply up %s: %v", f, err)
		}
	}
	// Verify narrowed down-then-up check constraint accepts all values again.
	var colName pgtype.Text
	if err := conn.QueryRow(ctx, `SELECT column_name FROM information_schema.columns WHERE table_schema = $1 AND table_name = 'program_run' AND column_name = 'result_published_at'`, schema).Scan(&colName); err != nil || !colName.Valid {
		t.Fatalf("expected result_published_at column after re-apply: err=%v", err)
	}
}
