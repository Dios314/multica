"use client";

import { cn } from "@multica/ui/lib/utils";
import type { IssueAssigneeType, IssueStatus } from "@multica/core/types";
import { useActorName } from "@multica/core/workspace/hooks";
import { ActorAvatar } from "../../common/actor-avatar";
import { useT } from "../../i18n";
import { blockedReasonLabel } from "../blocked-trigger-copy";
import { useIssueTriggerPreview } from "../hooks/use-issue-trigger-preview";

/**
 * Passive pre-trigger label for issue creation surfaces (MUL-3375 §4):
 * shows whether saving will start a run, driven by the unified backend
 * predicate (`useIssueTriggerPreview`, `isCreate: true`) — never a frontend
 * guess. No dialog, no blocking.
 *
 * Lives in its own leaf module so both `modals/create-issue.tsx` and
 * `editor/inline-create-issue-popover.tsx` can reuse it without creating a
 * circular import between `editor/` and `modals/`.
 */
export function CreateRunHint({
  assigneeType,
  assigneeId,
  status,
  projectId,
  className,
}: {
  assigneeType?: IssueAssigneeType;
  assigneeId?: string;
  status: IssueStatus;
  /** Project the new issue will belong to — Program admission depends on it. */
  projectId?: string | null;
  className?: string;
}) {
  const { t } = useT("modals");
  const { t: issuesT } = useT("issues");
  const { getActorName } = useActorName();
  const isProgram = assigneeType === "program";
  const isAgentLike = assigneeType === "agent" || assigneeType === "squad";
  const preview = useIssueTriggerPreview({
    isCreate: true,
    projectId,
    assigneeType: assigneeType ?? null,
    assigneeId: assigneeId ?? null,
    status,
    enabled: (isAgentLike || isProgram) && !!assigneeId,
  });

  // Reveal only after the predicate resolves so the band animates to the final
  // copy instead of flashing "parked" before the run preview lands.
  const ready = (isAgentLike || isProgram) && !!assigneeId && !preview.isLoading;
  const willStart = preview.totalCount > 0;
  const isSquad = assigneeType === "squad";
  const triggerAgentId = preview.triggers[0]?.agent_id ?? assigneeId;
  const programBlocked = isProgram
    ? preview.blocked.find((item) => item.target_type === "program")
    : undefined;
  const programName = preview.programs[0]?.name;

  // Avatar + copy mirror the flow. A squad doesn't "work" — its leader
  // evaluates and delegates — so the squad path keeps the squad as the subject
  // (avatar + name) and uses the leader-delegates copy. A single agent picks
  // the issue up directly; a parked issue shows whoever it was assigned to.
  let avatarType: string;
  let avatarId: string | undefined;
  let text: string;
  if (isProgram) {
    // A Program either starts exactly one run or is refused — never "parked".
    // A refused verdict names no target detail beyond the reason code, and an
    // older server that returns no Program verdict at all reads as unknown
    // rather than as a start.
    avatarType = "program";
    avatarId = assigneeId;
    text = willStart
      ? t(($) => $.run_confirm.create_will_start_program, {
          name: programName || getActorName("program", assigneeId ?? ""),
        })
      : t(($) => $.run_confirm.create_program_blocked, {
          reason: blockedReasonLabel(programBlocked?.reason_code ?? "", issuesT),
        });
  } else if (!willStart) {
    avatarType = assigneeType ?? "agent";
    avatarId = assigneeId;
    text = t(($) => $.run_confirm.create_parked);
  } else if (isSquad) {
    avatarType = "squad";
    avatarId = assigneeId;
    text = t(($) => $.run_confirm.create_will_start_squad, {
      name: getActorName("squad", assigneeId ?? ""),
    });
  } else {
    avatarType = "agent";
    avatarId = triggerAgentId;
    text = t(($) => $.run_confirm.create_will_start, {
      name: getActorName("agent", triggerAgentId ?? assigneeId ?? ""),
    });
  }

  return (
    <div
      className={cn(
        "grid shrink-0 transition-[grid-template-rows,opacity] duration-200 ease-ui-out motion-reduce:transition-none",
        ready ? "grid-rows-[1fr] opacity-100" : "grid-rows-[0fr] opacity-0",
      )}
      aria-hidden={!ready}
    >
      <div className="overflow-hidden">
        <div
          aria-live="polite"
          className={cn(
            "flex items-center gap-1.5 px-4 pb-1 pt-0.5 text-micro text-muted-foreground",
            className,
          )}
        >
          {avatarId && (
            <ActorAvatar
              actorType={avatarType}
              actorId={avatarId}
              size="sm"
              profileLink={false}
            />
          )}
          <span className="truncate">{text}</span>
        </div>
      </div>
    </div>
  );
}
