"use client";

import { useMemo, useState } from "react";
import { toast } from "sonner";
import { MoreHorizontal, Pencil, Plus, Search, Square } from "@multica/ui/icons";
import { clientErrorMessage } from "@multica/core/api";
import { useWorkspaceId } from "@multica/core/hooks";
import {
  useCancelProgramRun,
  useCreateProgram,
  useDisableProgram,
  useProgram,
  useProgramRuns,
  usePrograms,
  useUpdateProgram,
} from "@multica/core/programs";
import type { ProgramDetail, ProgramRun, ProgramSummary } from "@multica/core/types";
import { Badge } from "@multica/ui/components/ui/badge";
import { Checkbox } from "@multica/ui/components/ui/checkbox";
import { Button } from "@multica/ui/components/ui/button";
import { IconButton } from "@multica/ui/components/common/icon-button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from "@multica/ui/components/ui/dialog";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@multica/ui/components/ui/dropdown-menu";
import { Input } from "@multica/ui/components/ui/input";
import { Spinner } from "@multica/ui/components/ui/spinner";
import { CatalogHeader, CatalogRow, CatalogRows, CatalogTable } from "../settings/components/catalog-table";
import { SettingsTab } from "../settings/components/settings-layout";
import { useT } from "../i18n";

const PAGE_SIZE = 20;

/**
 * Settings → Programs: the workspace's saved Programs, their detail with a
 * read-only source preview, and each Program's Run history with its result.
 *
 * Nothing here is optimistic: a Program, a version and a Run exist only once
 * the server says so, and every write reports from its own mutation.
 */
export function ProgramsTab() {
  const { t } = useT("issues");
  const wsId = useWorkspaceId();
  const [query, setQuery] = useState("");
  const [includeDisabled, setIncludeDisabled] = useState(false);
  const [page, setPage] = useState(0);
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [createOpen, setCreateOpen] = useState(false);
  const [editing, setEditing] = useState<ProgramSummary | null>(null);

  const name = query.trim();
  const { programs, total, isLoading } = usePrograms(wsId, {
    name,
    includeDisabled,
    limit: PAGE_SIZE,
    offset: page * PAGE_SIZE,
  });
  const hasNext = (page + 1) * PAGE_SIZE < total;

  return (
    <SettingsTab
      title={t(($) => $.programs.title)}
      description={t(($) => $.programs.description)}
      scope="workspace"
      actions={
        <Button size="sm" onClick={() => setCreateOpen(true)}>
          <Plus aria-hidden className="size-3.5" />
          {t(($) => $.programs.create)}
        </Button>
      }
    >
      <div className="space-y-4">
        <div className="flex flex-wrap items-center gap-2">
          <div className="relative min-w-56 flex-1">
            <Search aria-hidden className="pointer-events-none absolute left-2.5 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
            <Input
              value={query}
              onChange={(e) => {
                setQuery(e.target.value);
                setPage(0);
              }}
              placeholder={t(($) => $.programs.search)}
              aria-label={t(($) => $.programs.search)}
              className="pl-8"
            />
          </div>
          <label className="flex items-center gap-2 text-caption text-muted-foreground">
            <Checkbox
              checked={includeDisabled}
              onCheckedChange={(checked) => {
                setIncludeDisabled(checked === true);
                setPage(0);
              }}
            />
            {t(($) => $.programs.include_disabled)}
          </label>
        </div>

        <CatalogTable columns="minmax(0,2fr) minmax(0,1fr) minmax(0,1fr)">
          <CatalogHeader>
            <span>{t(($) => $.programs.column_name)}</span>
            <span>{t(($) => $.programs.column_version)}</span>
            <span>{t(($) => $.programs.column_state)}</span>
          </CatalogHeader>
          <CatalogRows>
            {programs.map((program) => (
              <CatalogRow
                key={program.id}
                name={
                  <button
                    type="button"
                    className="min-w-0 truncate text-left text-body font-medium hover:underline"
                    onClick={() => setSelectedId(program.id)}
                  >
                    {program.name}
                  </button>
                }
                meta={
                  <>
                    <span className="truncate">{program.id}</span>
                    <span>{t(($) => $.programs.version, { version: program.current_version })}</span>
                    <span>
                      {program.disabled_at ? (
                        <Badge variant="secondary">{t(($) => $.programs.disabled)}</Badge>
                      ) : (
                        <Badge variant="outline">{t(($) => $.programs.enabled)}</Badge>
                      )}
                    </span>
                  </>
                }
                menu={
                  <DropdownMenu>
                    <DropdownMenuTrigger
                      render={
                        <IconButton
                          variant="ghost"
                          size="icon-sm"
                          label={t(($) => $.programs.actions)}
                        >
                          <MoreHorizontal aria-hidden className="size-4" />
                        </IconButton>
                      }
                    />
                    <DropdownMenuContent align="end">
                      <DropdownMenuItem onClick={() => setSelectedId(program.id)}>
                        {t(($) => $.programs.open)}
                      </DropdownMenuItem>
                      <DropdownMenuItem onClick={() => setEditing(program)}>
                        <Pencil aria-hidden className="size-3.5" />
                        {t(($) => $.programs.edit)}
                      </DropdownMenuItem>
                      <DisableProgramItem program={program} />
                    </DropdownMenuContent>
                  </DropdownMenu>
                }
              />
            ))}
            {!isLoading && programs.length === 0 && (
              <p className="px-4 py-6 text-caption text-muted-foreground">{t(($) => $.programs.empty)}</p>
            )}
          </CatalogRows>
        </CatalogTable>

        <div className="flex items-center justify-end gap-2">
          <Button variant="ghost" size="sm" disabled={page === 0} onClick={() => setPage((p) => Math.max(0, p - 1))}>
            {t(($) => $.programs.previous)}
          </Button>
          <Button variant="ghost" size="sm" disabled={!hasNext} onClick={() => setPage((p) => p + 1)}>
            {t(($) => $.programs.next)}
          </Button>
        </div>
      </div>

      {selectedId && <ProgramDetailDialog programId={selectedId} onClose={() => setSelectedId(null)} />}
      {createOpen && <ProgramWriteDialog mode="create" onClose={() => setCreateOpen(false)} />}
      {editing && (
        <ProgramWriteDialog
          mode="edit"
          program={editing}
          onClose={() => setEditing(null)}
        />
      )}
    </SettingsTab>
  );
}

function DisableProgramItem({ program }: { program: ProgramSummary }) {
  const { t } = useT("issues");
  const disable = useDisableProgram();
  return (
    <DropdownMenuItem
      disabled={Boolean(program.disabled_at) || disable.isPending}
      onClick={() => {
        disable.mutate(
          { id: program.id, expected_revision: program.revision },
          {
            onSuccess: () => toast.success(t(($) => $.programs.disabled_toast, { name: program.name })),
            onError: (err) => toast.error(clientErrorMessage(err) ?? t(($) => $.programs.write_error)),
          },
        );
      }}
    >
      <Square aria-hidden className="size-3.5" />
      {t(($) => $.programs.disable)}
    </DropdownMenuItem>
  );
}

function ProgramWriteDialog({
  mode,
  program,
  onClose,
}: {
  mode: "create" | "edit";
  program?: ProgramSummary;
  onClose: () => void;
}) {
  const { t } = useT("issues");
  const create = useCreateProgram();
  const update = useUpdateProgram();
  const [name, setName] = useState(program?.name ?? "");
  const [description, setDescription] = useState(program?.description ?? "");
  const [script, setScript] = useState("");
  const [open, setOpen] = useState(true);
  const close = () => {
    setOpen(false);
    onClose();
  };

  const pending = create.isPending || update.isPending;
  const submit = () => {
    // The outcome is reported from the mutation itself, so a dialog that
    // closes before the server answers still reports it.
    const onSuccess = () => {
      toast.success(
        mode === "create"
          ? t(($) => $.programs.created_toast, { name })
          : t(($) => $.programs.updated_toast, { name }),
      );
      close();
    };
    const onError = (err: unknown) => {
      toast.error(clientErrorMessage(err) ?? t(($) => $.programs.write_error));
    };
    if (mode === "create") {
      create.mutate({ name, description, script }, { onSuccess, onError });
      return;
    }
    if (!program) return;
    update.mutate(
      {
        id: program.id,
        expected_revision: program.revision,
        name,
        description,
        ...(script ? { script } : {}),
      },
      { onSuccess, onError },
    );
  };

  return (
    <Dialog open={open} onOpenChange={(next) => !next && close()}>
      <DialogContent className="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>
            {mode === "create" ? t(($) => $.programs.create) : t(($) => $.programs.edit)}
          </DialogTitle>
          <DialogDescription>{t(($) => $.programs.write_description)}</DialogDescription>
        </DialogHeader>
        <div className="space-y-3">
          <label className="block space-y-1.5">
            <span className="block text-caption font-medium">{t(($) => $.programs.column_name)}</span>
            <Input value={name} onChange={(e) => setName(e.target.value)} />
          </label>
          <label className="block space-y-1.5">
            <span className="block text-caption font-medium">{t(($) => $.programs.field_description)}</span>
            <Input value={description} onChange={(e) => setDescription(e.target.value)} />
          </label>
          <label className="block space-y-1.5">
            <span className="block text-caption font-medium">{t(($) => $.programs.field_script)}</span>
            <textarea
              value={script}
              onChange={(e) => setScript(e.target.value)}
              rows={10}
              spellCheck={false}
              placeholder={mode === "edit" ? t(($) => $.programs.script_unchanged) : undefined}
              className="w-full rounded-md border border-input bg-background p-2 font-mono text-caption"
            />
          </label>
          <div className="flex justify-end gap-2">
            <Button variant="ghost" size="sm" onClick={close}>
              {t(($) => $.programs.cancel)}
            </Button>
            <Button
              size="sm"
              onClick={submit}
              disabled={pending || !name.trim() || (mode === "create" && !script)}
            >
              {pending && <Spinner className="size-3.5" />}
              {t(($) => $.programs.save)}
            </Button>
          </div>
        </div>
      </DialogContent>
    </Dialog>
  );
}

function ProgramDetailDialog({ programId, onClose }: { programId: string; onClose: () => void }) {
  const { t } = useT("issues");
  const wsId = useWorkspaceId();
  const [open, setOpen] = useState(true);
  // Metadata and source are read separately: a caller who may not read the
  // source still sees the Program's metadata, version and Runs.
  const { data: detail } = useProgram(wsId, programId);
  const { data: withSource } = useProgram(wsId, programId, { includeSource: true });
  const { runs } = useProgramRuns(wsId, programId, { limit: 20, offset: 0 });
  const close = () => {
    setOpen(false);
    onClose();
  };

  return (
    <Dialog open={open} onOpenChange={(next) => !next && close()}>
      <DialogContent className="sm:max-w-3xl">
        <DialogHeader>
          <DialogTitle>{detail?.name ?? t(($) => $.programs.detail_title)}</DialogTitle>
          <DialogDescription>{t(($) => $.programs.detail_description)}</DialogDescription>
        </DialogHeader>
        {detail ? <ProgramDetailBody detail={detail} source={withSource?.script ?? null} /> : null}
        <div className="space-y-2">
          <h3 className="text-caption font-medium">{t(($) => $.programs.runs_title)}</h3>
          {runs.length === 0 && (
            <p className="text-caption text-muted-foreground">{t(($) => $.programs.runs_empty)}</p>
          )}
          {runs.map((run) => (
            <ProgramRunRow key={run.id} run={run} />
          ))}
        </div>
      </DialogContent>
    </Dialog>
  );
}

function ProgramDetailBody({ detail, source }: { detail: ProgramDetail; source: string | null }) {
  const { t } = useT("issues");
  return (
    <div className="space-y-3">
      <dl className="grid grid-cols-2 gap-x-4 gap-y-1 text-caption">
        <dt className="text-muted-foreground">{t(($) => $.programs.column_id)}</dt>
        <dd className="truncate">{detail.id}</dd>
        <dt className="text-muted-foreground">{t(($) => $.programs.column_version)}</dt>
        <dd>{detail.current_version}</dd>
        <dt className="text-muted-foreground">{t(($) => $.programs.column_digest)}</dt>
        <dd className="truncate font-mono">{detail.source_sha256}</dd>
        <dt className="text-muted-foreground">{t(($) => $.programs.column_state)}</dt>
        <dd>{detail.disabled_at ? t(($) => $.programs.disabled) : t(($) => $.programs.enabled)}</dd>
      </dl>
      {source ? (
        <pre className="max-h-64 overflow-auto whitespace-pre-wrap break-words rounded-lg border border-surface-border bg-muted/40 p-3 font-mono text-caption leading-5">
          {source}
        </pre>
      ) : (
        <p className="text-caption text-muted-foreground">{t(($) => $.programs.source_unavailable)}</p>
      )}
    </div>
  );
}

function ProgramRunRow({ run }: { run: ProgramRun }) {
  const { t } = useT("issues");
  const cancel = useCancelProgramRun();
  const cancellable = run.state === "queued" || run.state === "claimed" || run.state === "running";
  const result = useMemo(
    () => ({
      stdout: run.result?.stdout ?? "",
      stderr: run.result?.stderr ?? "",
      exitcode: run.result?.exitcode ?? null,
    }),
    [run.result],
  );

  return (
    <div className="space-y-2 rounded-lg border border-surface-border p-3">
      <div className="flex flex-wrap items-center gap-2 text-caption">
        <span className="font-medium">{run.state}</span>
        <span className="text-muted-foreground">{run.source_kind}</span>
        <span className="text-muted-foreground">{t(($) => $.programs.version, { version: run.program_version })}</span>
        <span className="truncate text-muted-foreground">{run.id}</span>
        {cancellable && (
          <Button
            variant="ghost"
            size="sm"
            disabled={cancel.isPending}
            onClick={() =>
              cancel.mutate(run.id, {
                onSuccess: () => toast.success(t(($) => $.programs.run_cancelled)),
                onError: (err) => toast.error(clientErrorMessage(err) ?? t(($) => $.programs.write_error)),
              })
            }
          >
            {t(($) => $.programs.cancel_run)}
          </Button>
        )}
      </div>
      <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-1 text-caption">
        <dt className="text-muted-foreground">{t(($) => $.programs.exitcode)}</dt>
        <dd>{result.exitcode === null ? t(($) => $.programs.no_exitcode) : result.exitcode}</dd>
        <dt className="text-muted-foreground">{t(($) => $.programs.stream_stdout)}</dt>
        <dd>
          <pre className="whitespace-pre-wrap break-words font-mono">
            {result.stdout}
            {run.stdout_truncated ? `\n${t(($) => $.programs.truncated)}` : ""}
          </pre>
        </dd>
        <dt className="text-muted-foreground">{t(($) => $.programs.stream_stderr)}</dt>
        <dd>
          <pre className="whitespace-pre-wrap break-words font-mono">
            {result.stderr}
            {run.stderr_truncated ? `\n${t(($) => $.programs.truncated)}` : ""}
          </pre>
        </dd>
      </dl>
    </div>
  );
}
