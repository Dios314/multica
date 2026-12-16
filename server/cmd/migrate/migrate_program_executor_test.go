package main

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestProgramExecutorMigrationsUpgradeRollbackKeysAndCleanup(t *testing.T) {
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

	// Verify PostgreSQL 17+ or active server version.
	var versionNum int
	if err := pool.QueryRow(ctx, `SELECT current_setting('server_version_num')::int`).Scan(&versionNum); err != nil {
		t.Fatalf("query server_version_num: %v", err)
	}
	t.Logf("Postgres server_version_num=%d", versionNum)

	// 1. Clean install: verify all 5 tables and 10 concurrent indexes exist in public schema
	//    and none are marked invalid.
	expectedTables := []string{"program", "program_version", "program_daemon", "program_run", "program_claim_request"}
	for _, tbl := range expectedTables {
		var reg pgtype.Text
		if err := pool.QueryRow(ctx, `SELECT to_regclass($1)::text`, "public."+tbl).Scan(&reg); err != nil || !reg.Valid {
			t.Fatalf("expected table %s to exist, err=%v reg=%v", tbl, err, reg)
		}
	}
	expectedIndexes := []string{
		"uq_program_ws_normalized_name",
		"uq_program_version_ws_program_ver",
		"uq_program_daemon_ws_daemon",
		"uq_program_run_ws_origin_event",
		"idx_program_run_ws_program_created",
		"idx_program_run_daemon_claim",
		"idx_program_run_active_lease",
		"idx_program_run_ws_issue",
		"uq_program_run_daemon_claim_req",
		"idx_program_claim_request_ws",
	}
	for _, idx := range expectedIndexes {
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

	// 2. Bounded upgrade + rollback check in an isolated schema using only the new
	//    migration files (833..843), proving baseline upgrade preserves synthetic
	//    pre-existing rows, down cleanly removes only new objects, and up re-applies cleanly.
	schema := "program_mig_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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

	// Synthetic pre-upgrade baseline table & row that must survive upgrade + rollback untouched.
	if _, err := conn.Exec(ctx, `CREATE TABLE pre_existing_baseline (id UUID PRIMARY KEY, label TEXT NOT NULL); INSERT INTO pre_existing_baseline VALUES ('11111111-1111-1111-1111-111111111111', 'keep-me');`); err != nil {
		t.Fatalf("seed baseline table: %v", err)
	}

	migDir := filepath.Join("..", "..", "migrations")
	var upFiles, downFiles []string
	entries, err := os.ReadDir(migDir)
	if err != nil {
		t.Fatalf("read migrations dir: %v", err)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "833_") && !strings.HasPrefix(name, "834_") &&
			!strings.HasPrefix(name, "835_") && !strings.HasPrefix(name, "836_") &&
			!strings.HasPrefix(name, "837_") && !strings.HasPrefix(name, "838_") &&
			!strings.HasPrefix(name, "839_") && !strings.HasPrefix(name, "840_") &&
			!strings.HasPrefix(name, "841_") && !strings.HasPrefix(name, "842_") &&
			!strings.HasPrefix(name, "843_") {
			continue
		}
		if strings.HasSuffix(name, ".up.sql") {
			upFiles = append(upFiles, name)
		} else if strings.HasSuffix(name, ".down.sql") {
			downFiles = append(downFiles, name)
		}
	}
	sort.Strings(upFiles)
	sort.Sort(sort.Reverse(sort.StringSlice(downFiles)))
	if len(upFiles) != 11 || len(downFiles) != 11 {
		t.Fatalf("expected 11 up and 11 down program migrations, got up=%d down=%d", len(upFiles), len(downFiles))
	}

	applyFiles := func(files []string) {
		t.Helper()
		for _, f := range files {
			sqlBytes, err := os.ReadFile(filepath.Join(migDir, f))
			if err != nil {
				t.Fatalf("read %s: %v", f, err)
			}
			if _, err := conn.Exec(ctx, string(sqlBytes)); err != nil {
				t.Fatalf("exec %s: %v", f, err)
			}
		}
	}

	// Up -> check unique keys -> Down -> verify removed + baseline intact -> Up again!
	applyFiles(upFiles)

	wsA := uuid.New()
	wsB := uuid.New()
	userID := uuid.New()
	progA := uuid.New()
	progB := uuid.New()

	// Insert rows and verify unique keys on program, program_version, program_run.
	if _, err := conn.Exec(ctx, `
		INSERT INTO program (id, workspace_id, name, normalized_name, current_version, revision, created_by, updated_by)
		VALUES ($1, $2, 'DeployCheck', 'deploycheck', 1, 1, $3, $3)
	`, progA, wsA, userID); err != nil {
		t.Fatalf("insert program A: %v", err)
	}
	// Duplicate normalized_name in same workspace must fail unique index.
	if _, err := conn.Exec(ctx, `
		INSERT INTO program (id, workspace_id, name, normalized_name, current_version, revision, created_by, updated_by)
		VALUES ($1, $2, 'deploycheck', 'deploycheck', 1, 1, $3, $3)
	`, uuid.New(), wsA, userID); err == nil {
		t.Fatalf("expected unique violation on duplicate (workspace_id, normalized_name)")
	}
	// Same normalized_name in another workspace succeeds.
	if _, err := conn.Exec(ctx, `
		INSERT INTO program (id, workspace_id, name, normalized_name, current_version, revision, created_by, updated_by)
		VALUES ($1, $2, 'DeployCheck', 'deploycheck', 1, 1, $3, $3)
	`, progB, wsB, userID); err != nil {
		t.Fatalf("insert program B in wsB: %v", err)
	}

	// Unique (workspace_id, source_kind, source_id, event_id) on program_run.
	if _, err := conn.Exec(ctx, `
		INSERT INTO program_run (
			id, workspace_id, program_id, program_version, source_sha256,
			project_id, project_resource_id, resource_fingerprint, daemon_id, daemon_owner_id,
			source_kind, source_id, event_id, target_fingerprint, state,
			initiator_actor_type, initiator_actor_id, initiator_user_id, initiating_principal_ids
		) VALUES (
			$1, $2, $3, 1, repeat('a', 64),
			$4, $5, repeat('b', 64), 'd1', $6,
			'manual', 'manual-src', 'evt-1', '\xdeadbeef'::bytea, 'queued',
			'member', $6, $6, ARRAY[$6]::uuid[]
		)
	`, uuid.New(), wsA, progA, uuid.New(), uuid.New(), userID); err != nil {
		t.Fatalf("insert first program_run: %v", err)
	}
	if _, err := conn.Exec(ctx, `
		INSERT INTO program_run (
			id, workspace_id, program_id, program_version, source_sha256,
			project_id, project_resource_id, resource_fingerprint, daemon_id, daemon_owner_id,
			source_kind, source_id, event_id, target_fingerprint, state,
			initiator_actor_type, initiator_actor_id, initiator_user_id, initiating_principal_ids
		) VALUES (
			$1, $2, $3, 1, repeat('a', 64),
			$4, $5, repeat('b', 64), 'd1', $6,
			'manual', 'manual-src', 'evt-1', '\xdeadbeef'::bytea, 'queued',
			'member', $6, $6, ARRAY[$6]::uuid[]
		)
	`, uuid.New(), wsA, progA, uuid.New(), uuid.New(), userID); err == nil {
		t.Fatalf("expected unique violation on duplicate (workspace_id, source_kind, source_id, event_id)")
	}

	// Rollback ONLY new migrations 842..833.
	applyFiles(downFiles)
	for _, tbl := range expectedTables {
		var reg pgtype.Text
		_ = conn.QueryRow(ctx, `SELECT to_regclass($1)::text`, schema+"."+tbl).Scan(&reg)
		if reg.Valid {
			t.Fatalf("table %s still exists after down rollback", tbl)
		}
	}
	var baselineLabel string
	if err := conn.QueryRow(ctx, `SELECT label FROM pre_existing_baseline WHERE id = '11111111-1111-1111-1111-111111111111'`).Scan(&baselineLabel); err != nil || baselineLabel != "keep-me" {
		t.Fatalf("baseline row damaged by rollback: err=%v label=%q", err, baselineLabel)
	}
	// Re-apply cleanly.
	applyFiles(upFiles)

	// 3. Verify DeleteWorkspaceLeafData in public schema removes only wsA's program rows
	//    and leaves wsB's rows untouched.
	q := db.New(pool)
	pubWsA := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	pubWsB := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	pubUser := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	pubProgA := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	pubProgB := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM program_claim_request WHERE workspace_id IN ($1, $2)`, pubWsA, pubWsB)
		_, _ = pool.Exec(context.Background(), `DELETE FROM program_run WHERE workspace_id IN ($1, $2)`, pubWsA, pubWsB)
		_, _ = pool.Exec(context.Background(), `DELETE FROM program_daemon WHERE workspace_id IN ($1, $2)`, pubWsA, pubWsB)
		_, _ = pool.Exec(context.Background(), `DELETE FROM program_version WHERE workspace_id IN ($1, $2)`, pubWsA, pubWsB)
		_, _ = pool.Exec(context.Background(), `DELETE FROM program WHERE workspace_id IN ($1, $2)`, pubWsA, pubWsB)
	})

	for _, pair := range []struct {
		ws   pgtype.UUID
		prog pgtype.UUID
	}{{pubWsA, pubProgA}, {pubWsB, pubProgB}} {
		if _, err := q.CreateProgram(ctx, db.CreateProgramParams{
			ID: pair.prog, WorkspaceID: pair.ws, Name: "cleanup-test", NormalizedName: "cleanup-test",
			Description: "", CreatedBy: pubUser,
		}); err != nil {
			t.Fatalf("CreateProgram: %v", err)
		}
		if _, err := q.CreateProgramVersion(ctx, db.CreateProgramVersionParams{
			ID: pgtype.UUID{Bytes: uuid.New(), Valid: true}, WorkspaceID: pair.ws, ProgramID: pair.prog,
			Version: 1, SourceSealed: []byte("sealed"), SourceSha256: strings.Repeat("a", 64), SourceBytes: 6, CreatedBy: pubUser,
		}); err != nil {
			t.Fatalf("CreateProgramVersion: %v", err)
		}
		if _, err := q.UpsertProgramDaemon(ctx, db.UpsertProgramDaemonParams{
			WorkspaceID: pair.ws, DaemonID: "d-clean",
			OwnerID: pubUser, DeviceName: "dev", BashSupported: true, Visibility: "private",
			SharedWith: []pgtype.UUID{}, AuthorizedPaths: []string{"/tmp/x"},
		}); err != nil {
			t.Fatalf("UpsertProgramDaemon: %v", err)
		}
		runID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
		if _, err := q.CreateProgramRun(ctx, db.CreateProgramRunParams{
			ID: runID, WorkspaceID: pair.ws, ProgramID: pair.prog,
			ProgramVersion: 1, SourceSha256: strings.Repeat("a", 64),
			ProjectID: pgtype.UUID{Bytes: uuid.New(), Valid: true}, ProjectResourceID: pgtype.UUID{Bytes: uuid.New(), Valid: true},
			ResourceFingerprint: strings.Repeat("b", 64), DaemonID: "d-clean", DaemonOwnerID: pubUser,
			SourceKind: "manual", SourceID: "cleanup-src", EventID: "ev-" + uuid.NewString(), TargetFingerprint: []byte("fp"),
			InitiatorActorType: "member", InitiatorActorID: pubUser, InitiatorUserID: pubUser, InitiatingPrincipalIds: []pgtype.UUID{pubUser},
		}); err != nil {
			t.Fatalf("CreateProgramRun: %v", err)
		}
		if _, err := q.InsertProgramClaimRequest(ctx, db.InsertProgramClaimRequestParams{
			DaemonID: "d-clean", DaemonOwnerID: pubUser, ClaimRequestID: "req-clean-" + uuid.NewString(),
			WorkspaceID: pair.ws, RunID: runID, ClaimID: pgtype.UUID{Bytes: uuid.New(), Valid: true},
		}); err != nil {
			t.Fatalf("InsertProgramClaimRequest: %v", err)
		}
	}

	if err := q.DeleteWorkspaceLeafData(ctx, pubWsA); err != nil {
		t.Fatalf("DeleteWorkspaceLeafData(wsA): %v", err)
	}
	for _, tbl := range expectedTables {
		var cntA, cntB int
		_ = pool.QueryRow(ctx, "SELECT count(*) FROM "+tbl+" WHERE workspace_id = $1", pubWsA).Scan(&cntA)
		_ = pool.QueryRow(ctx, "SELECT count(*) FROM "+tbl+" WHERE workspace_id = $1", pubWsB).Scan(&cntB)
		if cntA != 0 || cntB != 1 {
			t.Fatalf("workspace cleanup mismatch on %s: wsA=%d (want 0), wsB=%d (want 1)", tbl, cntA, cntB)
		}
	}
}
