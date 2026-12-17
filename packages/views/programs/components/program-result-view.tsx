"use client";

import { useId, useState } from "react";
import { ChevronRight, Terminal } from "@multica/ui/icons";
import {
  Collapsible,
  CollapsibleContent,
  CollapsibleTrigger,
} from "@multica/ui/components/ui/collapsible";
import { Badge } from "@multica/ui/components/ui/badge";
import { cn } from "@multica/ui/lib/utils";
import type { ProgramResultBody } from "@multica/core/programs";
import type { ProgramResultMetadata } from "@multica/core/types";
import { useT } from "../../i18n";

/**
 * Read-only view of one terminal Program result. It takes already-validated
 * data and carries no Issue, workspace or management dependency, so a later
 * surface (Autopilot) can render the same result without an Issue context.
 *
 * Every stream is literal preformatted text: output is data, never markup, and
 * never a mention, an instruction or a command.
 */
export interface ProgramResultViewProps {
  /** Validated three-key body, or `null` when the body could not be read. */
  result: ProgramResultBody | null;
  /** Trusted metadata outside the body: state, reason, truncation. */
  metadata?: ProgramResultMetadata | null;
  className?: string;
}

export function ProgramResultView({ result, metadata, className }: ProgramResultViewProps) {
  const { t } = useT("common");
  const name = metadata?.program_name?.trim();
  const state = metadata?.state?.trim();
  const reason = metadata?.reason?.trim();

  return (
    <div
      data-program-result
      className={cn("rounded-md border bg-muted/30", className)}
    >
      <div className="flex flex-wrap items-center gap-2 px-3 py-2">
        <Terminal aria-hidden className="size-3.5 shrink-0 text-muted-foreground" />
        <span className="min-w-0 truncate text-caption font-medium text-foreground">
          {name || t(($) => $.program_result.program)}
        </span>
        <Badge variant="outline" className="h-4 px-1.5 text-micro">
          {stateLabel(state, t)}
        </Badge>
        <span className="text-micro text-muted-foreground">{exitLabel(result, t)}</span>
      </div>

      {reason ? (
        <p className="px-3 pb-2 text-caption text-muted-foreground">{reason}</p>
      ) : null}

      {result ? (
        <>
          <StreamDisclosure
            label={t(($) => $.program_result.stdout)}
            value={result.stdout}
            truncated={metadata?.stdout_truncated === true}
          />
          <StreamDisclosure
            label={t(($) => $.program_result.stderr)}
            value={result.stderr}
            truncated={metadata?.stderr_truncated === true}
          />
        </>
      ) : (
        <p className="px-3 pb-3 text-caption text-muted-foreground">
          {t(($) => $.program_result.body_unavailable)}
        </p>
      )}
    </div>
  );
}

type CommonT = ReturnType<typeof useT<"common">>["t"];

function stateLabel(state: string | undefined, t: CommonT): string {
  switch (state) {
    case "succeeded":
      return t(($) => $.program_result.state_succeeded);
    case "failed":
      return t(($) => $.program_result.state_failed);
    case "cancelled":
      return t(($) => $.program_result.state_cancelled);
    case "expired":
      return t(($) => $.program_result.state_expired);
    default:
      return t(($) => $.program_result.state_unknown);
  }
}

// Zero, a nonzero code, "no exit code" and "unavailable" are four different
// outcomes; collapsing them would fabricate a success or a failure.
function exitLabel(result: ProgramResultBody | null, t: CommonT): string {
  if (!result || !result.exitcodeKnown) return t(($) => $.program_result.exit_unavailable);
  if (result.exitcode === null) return t(($) => $.program_result.exit_none);
  return t(($) => $.program_result.exit_code, { code: result.exitcode });
}

function StreamDisclosure({
  label,
  value,
  truncated,
}: {
  label: string;
  value: string | null;
  truncated: boolean;
}) {
  const { t } = useT("common");
  const [open, setOpen] = useState(false);
  const panelId = useId();

  return (
    <Collapsible open={open} onOpenChange={setOpen} className="border-t">
      <CollapsibleTrigger
        aria-controls={panelId}
        className="flex w-full items-center gap-1.5 px-3 py-1.5 text-left text-caption text-muted-foreground hover:text-foreground"
      >
        <ChevronRight
          aria-hidden
          className={cn(
            "size-3.5 shrink-0 transition-transform duration-[180ms] ease-ui-out motion-reduce:transition-none",
            open && "rotate-90",
          )}
        />
        <span className="min-w-0 truncate">{label}</span>
        {truncated ? (
          <span className="shrink-0 text-micro">{t(($) => $.program_result.truncated)}</span>
        ) : null}
      </CollapsibleTrigger>
      <CollapsibleContent id={panelId}>
        {value === null ? (
          <p className="px-3 pb-2 text-caption text-muted-foreground">
            {t(($) => $.program_result.stream_unavailable)}
          </p>
        ) : value === "" ? (
          <p className="px-3 pb-2 text-caption text-muted-foreground">
            {t(($) => $.program_result.stream_empty)}
          </p>
        ) : (
          <pre className="max-h-96 overflow-auto whitespace-pre-wrap break-words px-3 pb-2 font-mono text-caption text-foreground">
            {value}
          </pre>
        )}
      </CollapsibleContent>
    </Collapsible>
  );
}
