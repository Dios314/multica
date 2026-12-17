export type ProgramKind = "bash" | (string & {});

export interface ProgramSummary {
  id: string;
  workspace_id: string;
  name: string;
  description: string;
  kind: ProgramKind;
  current_version: number;
  revision: number;
  disabled_at: string | null;
  created_at: string;
  updated_at: string;
}

export interface ListProgramsResponse {
  programs: ProgramSummary[];
  total: number;
}

export interface ProgramDetail extends ProgramSummary {
  source_sha256: string;
  source_bytes: number;
  /** Present only when the caller may read the source; never editable. */
  script?: string | null;
}

export interface ProgramRunResult {
  stdout: string;
  stderr: string;
  /** Normal exit code; null when the Run ended without one. */
  exitcode: number | null;
}

export interface ProgramRun {
  id: string;
  workspace_id: string;
  program_id: string;
  program_version: number;
  source_sha256: string;
  project_id: string;
  project_resource_id: string;
  daemon_id: string;
  source_kind: string;
  source_id: string;
  event_id: string;
  issue_id?: string | null;
  initiator_actor_type: string;
  initiator_actor_id: string;
  state: ProgramRunState;
  reason?: string;
  stdout_truncated: boolean;
  stderr_truncated: boolean;
  result: ProgramRunResult;
  cancel_requested_at?: string | null;
  started_at?: string | null;
  finished_at?: string | null;
  created_at: string;
  updated_at: string;
}

export interface ListProgramRunsResponse {
  runs: ProgramRun[];
  total: number;
}

export type ProgramRunState =
  | "queued"
  | "claimed"
  | "running"
  | "succeeded"
  | "failed"
  | "cancelled"
  | "expired"
  | (string & {});

export interface ProgramResultMetadata {
  program_id: string;
  program_name: string;
  program_disabled?: boolean;
  run_id: string;
  state: ProgramRunState;
  exitcode: number | null;
  stdout_truncated?: boolean;
  stderr_truncated?: boolean;
  reason?: string;
  summary?: boolean;
}
