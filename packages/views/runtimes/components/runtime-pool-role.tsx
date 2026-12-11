"use client";

import { useEffect, useState } from "react";
import { toast } from "sonner";
import type { AgentRuntime, RuntimePoolRole } from "@multica/core/types";
import { useFeatureEnabled } from "@multica/core/config";
import { AGENT_POOLS_V1_FLAG } from "@multica/core/feature-flags";
import { useWorkspaceId } from "@multica/core/hooks";
import { useUpdateRuntime } from "@multica/core/runtimes/mutations";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@multica/ui/components/ui/select";
import { ObjectPanelSection } from "../../layout/object-page";
import { runtimeCanJoinPool } from "../../agents/components/pool-tools";
import { useT } from "../../i18n";

const POOL_ROLES: RuntimePoolRole[] = ["none", "team", "personal"];

function poolRoleOf(runtime: AgentRuntime): RuntimePoolRole {
  const role = runtime.pool_role;
  return role === "team" || role === "personal" ? role : "none";
}

/**
 * The runtime that speaks for a machine's pool role. The server applies a
 * role to every runtime its owner has on the machine, so the viewer's own
 * runtime is the one to edit; anyone else reads the role from any of them.
 * `mixed` is set when that owner's runtimes on the machine disagree (e.g. a
 * tool added before new tools inherited the machine's role): choosing a role
 * applies it to all of them.
 */
export function machinePoolRoleRuntime(
  runtimes: AgentRuntime[],
  currentUserId: string | null | undefined,
): { runtime: AgentRuntime; canEdit: boolean; mixed: boolean } | null {
  const eligible = runtimes.filter(runtimeCanJoinPool);
  const own = currentUserId
    ? eligible.find((runtime) => runtime.owner_id === currentUserId)
    : undefined;
  const speaker = own ?? eligible[0];
  if (!speaker) return null;
  const roles = new Set(
    eligible
      .filter((runtime) => runtime.owner_id === speaker.owner_id)
      .map(poolRoleOf),
  );
  return { runtime: speaker, canEdit: Boolean(own), mixed: roles.size > 1 };
}

/**
 * Whether this machine lends its CLIs to pooled agents (owner only). Choosing
 * a role applies to every runtime the owner has on the machine.
 */
export function RuntimePoolRoleControl({
  runtime,
  canEdit,
  machineLevel = false,
  mixed = false,
}: {
  runtime: AgentRuntime;
  canEdit: boolean;
  /** Shown on the machine page, where the machine-wide scope is implied. */
  machineLevel?: boolean;
  /** The owner's runtimes on this machine have different roles. */
  mixed?: boolean;
}) {
  const { t } = useT("runtimes");
  const wsId = useWorkspaceId();
  const updateRuntime = useUpdateRuntime(wsId);
  const savedRole = poolRoleOf(runtime);
  // The update is not optimistic; hold the choice until the refetched
  // runtime carries it, so the select and its note follow the click.
  const [pending, setPending] = useState<RuntimePoolRole | null>(null);
  useEffect(() => setPending(null), [savedRole, mixed]);
  const role: RuntimePoolRole | null = pending ?? (mixed ? null : savedRole);
  const mixedLabel = t(($) => $.detail.pool_role_mixed);
  const items = Object.fromEntries(
    POOL_ROLES.map((value) => [value, t(($) => $.detail.pool_role_label[value])]),
  ) as Record<RuntimePoolRole, string>;

  if (!canEdit) {
    return (
      <span className="text-caption text-muted-foreground">
        {mixed ? mixedLabel : items[savedRole]}
      </span>
    );
  }

  // Re-applying the current role is allowed: the server applies it to every
  // runtime the owner has on the machine, which repairs a mixed machine.
  const change = (next: RuntimePoolRole) => {
    setPending(next);
    // The control can unmount (navigation) before the request settles, so
    // the failure toast rides the returned promise rather than per-call
    // mutate callbacks.
    void updateRuntime
      .mutateAsync({ runtimeId: runtime.id, patch: { pool_role: next } })
      .catch((err: unknown) => {
        setPending(null);
        toast.error(
          err instanceof Error && err.message
            ? err.message
            : t(($) => $.detail.pool_role_toast_failed),
        );
      });
  };

  return (
    <div className="space-y-1.5">
      <Select
        items={items}
        value={role}
        onValueChange={(value) => {
          if (value) change(value as RuntimePoolRole);
        }}
        disabled={updateRuntime.isPending}
      >
        <SelectTrigger
          size="sm"
          className="w-full"
          aria-label={t(($) => $.detail.pool_role_title)}
        >
          <SelectValue placeholder={mixedLabel} />
        </SelectTrigger>
        <SelectContent>
          {POOL_ROLES.map((value) => (
            <SelectItem key={value} value={value}>
              {items[value]}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
      {role === null ? (
        <p className="text-caption text-muted-foreground">
          {t(($) => $.detail.pool_role_mixed_hint)}
        </p>
      ) : null}
      {role === "team" ? (
        <p className="text-caption text-muted-foreground">
          {t(($) => $.detail.pool_role_team_hint)}
        </p>
      ) : null}
      {machineLevel ? null : (
        <p className="text-caption text-muted-foreground">
          {t(($) => $.detail.pool_role_machine_hint)}
        </p>
      )}
    </div>
  );
}

/**
 * The "Pool role" panel section. Renders nothing while the pools flag is off
 * or for a runtime that cannot join the pool (cloud, or no machine).
 */
export function RuntimePoolRoleSection({
  runtime,
  canEdit,
  machineLevel = false,
  mixed = false,
}: {
  runtime: AgentRuntime;
  canEdit: boolean;
  machineLevel?: boolean;
  mixed?: boolean;
}) {
  const { t } = useT("runtimes");
  const enabled = useFeatureEnabled(AGENT_POOLS_V1_FLAG, false);
  if (!enabled || !runtimeCanJoinPool(runtime)) return null;
  return (
    <ObjectPanelSection title={t(($) => $.detail.pool_role_title)}>
      <div className="pr-0.5 pt-1">
        <RuntimePoolRoleControl
          runtime={runtime}
          canEdit={canEdit}
          machineLevel={machineLevel}
          mixed={mixed}
        />
      </div>
    </ObjectPanelSection>
  );
}
