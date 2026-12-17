import { queryOptions, useQuery } from "@tanstack/react-query";
import { api } from "../api";
import type { ListProgramRunsResponse, ListProgramsResponse, ProgramDetail, ProgramRun } from "../types";

export interface ListProgramsQueryParams {
  includeDisabled?: boolean;
  name?: string;
  limit?: number;
  offset?: number;
}

export interface ListProgramRunsQueryParams {
  limit?: number;
  offset?: number;
}

export const programKeys = {
  all: (wsId: string) => ["workspaces", wsId, "programs"] as const,
  list: (wsId: string, params?: ListProgramsQueryParams) =>
    [
      ...programKeys.all(wsId),
      "list",
      {
        includeDisabled: params?.includeDisabled ?? false,
        name: params?.name ?? "",
        limit: params?.limit ?? 100,
        offset: params?.offset ?? 0,
      },
    ] as const,
  detail: (wsId: string, programId: string, includeSource = false) =>
    [...programKeys.all(wsId), "detail", programId, { includeSource }] as const,
  runs: (wsId: string, programId: string, params?: ListProgramRunsQueryParams) =>
    [
      ...programKeys.all(wsId),
      "runs",
      programId,
      { limit: params?.limit ?? 50, offset: params?.offset ?? 0 },
    ] as const,
  run: (wsId: string, runId: string) => [...programKeys.all(wsId), "run", runId] as const,
};

/**
 * Workspace-scoped list of Program metadata summaries (`GET /api/programs`).
 * Never requests script source; intended for pickers and actor label display.
 */
export function programListOptions(
  wsId: string,
  params?: ListProgramsQueryParams,
) {
  return queryOptions<ListProgramsResponse>({
    queryKey: programKeys.list(wsId, params),
    queryFn: () =>
      api.listPrograms({
        include_disabled: params?.includeDisabled ?? false,
        ...(params?.name ? { name: params.name } : {}),
        limit: params?.limit ?? 100,
        offset: params?.offset ?? 0,
      }),
    staleTime: 60 * 1000,
    gcTime: 5 * 60 * 1000,
  });
}

export function usePrograms(
  wsId: string | null | undefined,
  params?: ListProgramsQueryParams & { enabled?: boolean },
) {
  const { enabled = true, ...queryParams } = params ?? {};
  const query = useQuery({
    ...programListOptions(wsId ?? "", queryParams),
    enabled: Boolean(wsId) && enabled,
  });
  return {
    ...query,
    programs: query.data?.programs ?? [],
    total: query.data?.total ?? 0,
  };
}

/**
 * Display name for one Program actor. Disabled Programs are included so an
 * assignment or result authored before a Program was disabled still names its
 * actor. Reads summaries only — never script source — and stays disabled until
 * a Program actor is actually rendered.
 */
export function useProgramName(
  wsId: string | null | undefined,
  programId: string | null | undefined,
): string | null {
  const { data } = useQuery<ListProgramsResponse>({
    queryKey: programKeys.list(wsId ?? "", { includeDisabled: true }),
    queryFn: () =>
      api.listPrograms({ include_disabled: true, limit: 100, offset: 0 }),
    enabled: Boolean(wsId) && Boolean(programId),
    staleTime: 60 * 1000,
    gcTime: 5 * 60 * 1000,
  });
  if (!programId) return null;
  return data?.programs?.find((program) => program.id === programId)?.name ?? null;
}

/**
 * One Program's metadata and, when the caller may read it, its saved source.
 * The source is rendered read-only; nothing here can submit it.
 */
export function programDetailOptions(wsId: string, programId: string, includeSource = false) {
  return queryOptions<ProgramDetail>({
    queryKey: programKeys.detail(wsId, programId, includeSource),
    queryFn: () => api.getProgram(programId, { include_source: includeSource }),
    enabled: Boolean(wsId) && Boolean(programId),
    staleTime: 30 * 1000,
    gcTime: 5 * 60 * 1000,
  });
}

export function useProgram(
  wsId: string | null | undefined,
  programId: string | null | undefined,
  options?: { includeSource?: boolean; enabled?: boolean },
) {
  const { includeSource = false, enabled = true } = options ?? {};
  return useQuery({
    ...programDetailOptions(wsId ?? "", programId ?? "", includeSource),
    enabled: Boolean(wsId) && Boolean(programId) && enabled,
  });
}

export function programRunsOptions(
  wsId: string,
  programId: string,
  params?: ListProgramRunsQueryParams,
) {
  return queryOptions<ListProgramRunsResponse>({
    queryKey: programKeys.runs(wsId, programId, params),
    queryFn: () =>
      api.listProgramRuns(programId, {
        limit: params?.limit ?? 50,
        offset: params?.offset ?? 0,
      }),
    enabled: Boolean(wsId) && Boolean(programId),
    staleTime: 10 * 1000,
    gcTime: 5 * 60 * 1000,
  });
}

export function useProgramRuns(
  wsId: string | null | undefined,
  programId: string | null | undefined,
  params?: ListProgramRunsQueryParams & { enabled?: boolean },
) {
  const { enabled = true, ...queryParams } = params ?? {};
  const query = useQuery({
    ...programRunsOptions(wsId ?? "", programId ?? "", queryParams),
    enabled: Boolean(wsId) && Boolean(programId) && enabled,
  });
  return { ...query, runs: query.data?.runs ?? [], total: query.data?.total ?? 0 };
}

export function programRunOptions(wsId: string, runId: string) {
  return queryOptions<ProgramRun>({
    queryKey: programKeys.run(wsId, runId),
    queryFn: () => api.getProgramRun(runId),
    enabled: Boolean(wsId) && Boolean(runId),
    staleTime: 10 * 1000,
    gcTime: 5 * 60 * 1000,
  });
}

export function useProgramRun(
  wsId: string | null | undefined,
  runId: string | null | undefined,
  options?: { enabled?: boolean },
) {
  return useQuery({
    ...programRunOptions(wsId ?? "", runId ?? ""),
    enabled: Boolean(wsId) && Boolean(runId) && (options?.enabled ?? true),
  });
}
