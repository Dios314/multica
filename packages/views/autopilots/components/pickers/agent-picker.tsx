"use client";

import { useMemo, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Bot, CircleDashed } from "@multica/ui/icons";
import { useWorkspaceId } from "@multica/core/hooks";
import { isAgentRuntimeBound } from "@multica/core/agents";
import { agentListOptions, squadListOptions } from "@multica/core/workspace/queries";
import { usePrograms } from "@multica/core/programs";
import type { AutopilotAssigneeType } from "@multica/core/types";
import { ActorAvatar } from "../../../common/actor-avatar";
import {
  PropertyPicker,
  PickerItem,
  PickerSection,
  PickerEmpty,
} from "../../../issues/components/pickers/property-picker";
import { useT } from "../../../i18n";
import { matchesPinyin } from "../../../editor/extensions/pinyin-match";

export interface AssigneeSelection {
  type: AutopilotAssigneeType;
  id: string;
}

export function AgentPicker({
  assignee,
  onChange,
  trigger: customTrigger,
  triggerRender,
  emptyOption,
  align = "start",
  allowPrograms = true,
}: {
  assignee: AssigneeSelection | null;
  onChange: (next: AssigneeSelection) => void;
  trigger?: React.ReactNode;
  triggerRender?: React.ReactElement;
  emptyOption?: { label: string; onSelect: () => void };
  align?: "start" | "center" | "end";
  /** Surfaces that only assign agents and squads pass false. */
  allowPrograms?: boolean;
}) {
  const { t } = useT("autopilots");
  const wsId = useWorkspaceId();
  const [open, setOpen] = useState(false);
  const [filter, setFilter] = useState("");
  const { data: agents = [] } = useQuery(agentListOptions(wsId));
  const { data: squads = [] } = useQuery(squadListOptions(wsId));
  const { programs } = usePrograms(wsId, { enabled: allowPrograms });

  const activeAgents = useMemo(() => agents.filter((a) => !a.archived_at), [agents]);
  const activeSquads = useMemo(() => squads.filter((s) => !s.archived_at), [squads]);
  // A disabled Program can no longer be bound to an Autopilot; it stays listed
  // so an existing selection still reads, but it cannot be picked.
  const selectablePrograms = useMemo(
    () => (allowPrograms ? programs.filter((p) => !p.disabled_at) : []),
    [programs, allowPrograms],
  );
  const agentsById = useMemo(
    () => new Map(activeAgents.map((agent) => [agent.id, agent])),
    [activeAgents],
  );

  const selectedAgent =
    assignee?.type === "agent" ? activeAgents.find((a) => a.id === assignee.id) : undefined;
  const selectedSquad =
    assignee?.type === "squad" ? activeSquads.find((s) => s.id === assignee.id) : undefined;
  const selectedProgram =
    assignee?.type === "program" ? programs.find((p) => p.id === assignee.id) : undefined;
  const selectedName = selectedAgent?.name ?? selectedSquad?.name ?? selectedProgram?.name;

  const query = filter.trim().toLowerCase();
  const matches = (name: string) =>
    !query || name.toLowerCase().includes(query) || matchesPinyin(name, query);
  const filteredAgents = activeAgents.filter((a) => matches(a.name));
  const filteredSquads = activeSquads.filter((s) => matches(s.name));
  const filteredPrograms = selectablePrograms.filter((p) => matches(p.name));

  const isSelected = (type: AutopilotAssigneeType, id: string) =>
    assignee?.type === type && assignee?.id === id;

  const handlePick = (type: AutopilotAssigneeType, id: string) => {
    onChange({ type, id });
    setOpen(false);
  };

  return (
    <PropertyPicker
      open={open}
      onOpenChange={setOpen}
      width="w-56"
      align={align}
      searchable
      searchPlaceholder={t(($) => $.agent_picker.filter_placeholder)}
      onSearchChange={setFilter}
      triggerRender={triggerRender}
      trigger={
        customTrigger ?? (
          <>
            {assignee && (selectedAgent || selectedSquad || selectedProgram) ? (
              <>
                <ActorAvatar
                  actorType={assignee.type}
                  actorId={assignee.id}
                  size="sm"
                  showStatusDot={assignee.type === "agent"}
                />
                <span className="truncate">{selectedName}</span>
              </>
            ) : !assignee && emptyOption ? (
              <>
                <CircleDashed className="size-3 text-muted-foreground" />
                <span>{emptyOption.label}</span>
              </>
            ) : (
              <>
                <Bot className="size-3" />
                <span>{t(($) => $.agent_picker.select_assignee)}</span>
              </>
            )}
          </>
        )
      }
    >
      {emptyOption && (
        <PickerItem
          emptyValue
          selected={!assignee}
          onClick={() => {
            emptyOption.onSelect();
            setOpen(false);
          }}
        >
          <CircleDashed className="size-4 text-muted-foreground" />
          <span>{emptyOption.label}</span>
        </PickerItem>
      )}
      {filteredAgents.length === 0 && filteredSquads.length === 0 && filteredPrograms.length === 0 ? (
        <PickerEmpty />
      ) : (
        <>
          {filteredAgents.length > 0 && (
            <PickerSection label={t(($) => $.agent_picker.agents_group)}>
              {filteredAgents.map((a) => {
                const runtimeBound = isAgentRuntimeBound(a);
                return (
                  <PickerItem
                    key={a.id}
                    selected={isSelected("agent", a.id)}
                    disabled={!runtimeBound}
                    tooltip={
                      runtimeBound
                        ? undefined
                        : t(($) => $.agent_picker.agent_runtime_required)
                    }
                    onClick={() => handlePick("agent", a.id)}
                  >
                    <ActorAvatar actorType="agent" actorId={a.id} size="sm" showStatusDot />
                    <span className="truncate">{a.name}</span>
                  </PickerItem>
                );
              })}
            </PickerSection>
          )}
          {filteredPrograms.length > 0 && (
            <PickerSection label={t(($) => $.agent_picker.programs_group)}>
              {filteredPrograms.map((p) => (
                <PickerItem
                  key={p.id}
                  selected={isSelected("program", p.id)}
                  onClick={() => handlePick("program", p.id)}
                >
                  <ActorAvatar actorType="program" actorId={p.id} size="sm" />
                  <span className="truncate">{p.name}</span>
                </PickerItem>
              ))}
            </PickerSection>
          )}
          {filteredSquads.length > 0 && (
            <PickerSection label={t(($) => $.agent_picker.squads_group)}>
              {filteredSquads.map((s) => {
                const leader = agentsById.get(s.leader_id);
                const runtimeBound = !!leader && isAgentRuntimeBound(leader);
                return (
                  <PickerItem
                    key={s.id}
                    selected={isSelected("squad", s.id)}
                    disabled={!runtimeBound}
                    tooltip={
                      runtimeBound
                        ? undefined
                        : t(($) => $.agent_picker.squad_runtime_required)
                    }
                    onClick={() => handlePick("squad", s.id)}
                  >
                    <ActorAvatar actorType="squad" actorId={s.id} size="sm" />
                    <span className="truncate">{s.name}</span>
                  </PickerItem>
                );
              })}
            </PickerSection>
          )}
        </>
      )}
    </PropertyPicker>
  );
}
