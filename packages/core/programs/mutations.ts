import { useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "../api";
import { useWorkspaceId } from "../hooks";
import type { ProgramDetail, ProgramRun } from "../types";
import { programKeys } from "./queries";

export interface CreateProgramInput {
  name: string;
  description?: string;
  script: string;
}

export interface UpdateProgramInput {
  id: string;
  expected_revision: number;
  name?: string;
  description?: string;
  script?: string;
}

export interface DisableProgramInput {
  id: string;
  expected_revision: number;
}

/**
 * Program writes never apply optimistically: a Program, its version and its
 * Runs exist only once the server says so. Each mutation reports from its own
 * callbacks, so a dialog that closes before the server answers still reports
 * the outcome, and invalidates the workspace-scoped Program queries on settle.
 */
export function useCreateProgram() {
  const qc = useQueryClient();
  const wsId = useWorkspaceId();
  return useMutation({
    mutationKey: [...programKeys.all(wsId), "create"],
    mutationFn: (input: CreateProgramInput): Promise<ProgramDetail> => api.createProgram(input),
    onSettled: () => {
      void qc.invalidateQueries({ queryKey: programKeys.all(wsId) });
    },
  });
}

export function useUpdateProgram() {
  const qc = useQueryClient();
  const wsId = useWorkspaceId();
  return useMutation({
    mutationKey: [...programKeys.all(wsId), "update"],
    mutationFn: ({ id, ...data }: UpdateProgramInput): Promise<ProgramDetail> =>
      api.updateProgram(id, data),
    onSettled: (_data, _error, variables) => {
      void qc.invalidateQueries({ queryKey: programKeys.all(wsId) });
      void qc.invalidateQueries({ queryKey: programKeys.detail(wsId, variables.id, true) });
      void qc.invalidateQueries({ queryKey: programKeys.detail(wsId, variables.id, false) });
    },
  });
}

export function useDisableProgram() {
  const qc = useQueryClient();
  const wsId = useWorkspaceId();
  return useMutation({
    mutationKey: [...programKeys.all(wsId), "disable"],
    mutationFn: ({ id, expected_revision }: DisableProgramInput): Promise<ProgramDetail> =>
      api.disableProgram(id, { expected_revision }),
    onSettled: (_data, _error, variables) => {
      void qc.invalidateQueries({ queryKey: programKeys.all(wsId) });
      void qc.invalidateQueries({ queryKey: programKeys.detail(wsId, variables.id, true) });
      void qc.invalidateQueries({ queryKey: programKeys.detail(wsId, variables.id, false) });
    },
  });
}

export function useCancelProgramRun() {
  const qc = useQueryClient();
  const wsId = useWorkspaceId();
  return useMutation({
    mutationKey: [...programKeys.all(wsId), "cancel-run"],
    mutationFn: (runId: string): Promise<ProgramRun> => api.cancelProgramRun(runId),
    onSettled: (_data, _error, runId) => {
      void qc.invalidateQueries({ queryKey: programKeys.run(wsId, runId) });
      void qc.invalidateQueries({ queryKey: [...programKeys.all(wsId), "runs"] });
    },
  });
}
