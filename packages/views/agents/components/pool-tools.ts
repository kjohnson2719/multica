import { isRuntimeUsableForUser } from "@multica/core/runtimes";
import type { AgentRuntime } from "@multica/core/types";

/** A CLI a pooled agent can run with, and how many pool machines have it online. */
export interface PoolToolOption {
  provider: string;
  machinesOnline: number;
}

/** The pooled agent's tool: a built-in provider or a custom runtime profile. */
export interface PoolTool {
  provider?: string | null;
  profileId?: string | null;
}

const QODER_PROVIDER = "qoder_cloud";

/**
 * Only a local runtime that belongs to a machine can join the pool; the server
 * refuses a pool role for anything else.
 */
export function runtimeCanJoinPool(runtime: AgentRuntime): boolean {
  return runtime.runtime_mode === "local" && !!runtime.daemon_id;
}

/** Whether this runtime may take a pooled run this user starts. */
export function runtimeServesPoolFor(
  runtime: AgentRuntime,
  currentUserId: string | null,
): boolean {
  const role = runtime.pool_role ?? "none";
  if (role === "team") return true;
  return role === "personal" && !!currentUserId && runtime.owner_id === currentUserId;
}

function matchesTool(runtime: AgentRuntime, tool: PoolTool): boolean {
  if (tool.profileId) return runtime.profile_id === tool.profileId;
  return !!tool.provider && !runtime.profile_id && runtime.provider === tool.provider;
}

/**
 * The built-in CLIs found on the workspace's machines, each with the number of
 * machines that would run it for this user right now. Custom runtime profiles
 * are not offered here.
 */
export function buildPoolToolOptions(
  runtimes: AgentRuntime[],
  currentUserId: string | null,
): PoolToolOption[] {
  const machinesByProvider = new Map<string, Set<string>>();
  for (const runtime of runtimes) {
    if (
      !runtimeCanJoinPool(runtime) ||
      runtime.profile_id ||
      runtime.provider === QODER_PROVIDER
    ) {
      continue;
    }
    const machines = machinesByProvider.get(runtime.provider) ?? new Set<string>();
    machinesByProvider.set(runtime.provider, machines);
    if (runtime.status === "online" && runtimeServesPoolFor(runtime, currentUserId)) {
      machines.add(runtime.daemon_id!);
    }
  }
  return [...machinesByProvider.entries()]
    .map(([provider, machines]) => ({ provider, machinesOnline: machines.size }))
    .sort((a, b) => a.provider.localeCompare(b.provider));
}

/**
 * The runtime whose model catalog stands in for a pooled agent's tool: an
 * online runtime with that tool which this user can read, preferring one in
 * the pool. Null disables model discovery.
 */
export function poolDiscoveryRuntime(
  runtimes: AgentRuntime[],
  tool: PoolTool,
  currentUserId: string | null,
): AgentRuntime | null {
  const candidates = runtimes.filter(
    (runtime) =>
      runtimeCanJoinPool(runtime) &&
      matchesTool(runtime, tool) &&
      runtime.status === "online" &&
      isRuntimeUsableForUser(runtime, currentUserId),
  );
  return (
    candidates.find((runtime) => runtimeServesPoolFor(runtime, currentUserId)) ??
    candidates[0] ??
    null
  );
}
