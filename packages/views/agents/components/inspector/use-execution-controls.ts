"use client";

import { useCallback, useMemo } from "react";
import { useQuery } from "@tanstack/react-query";
import { agentPlacementMode } from "@multica/core/agents";
import type { Agent, AgentRuntime } from "@multica/core/types";
import {
  isRuntimeUsableForUser,
  providerDisplayName,
  runtimeModelsOptions,
} from "@multica/core/runtimes";
import { useT } from "../../../i18n";
import { buildPoolToolOptions, poolDiscoveryRuntime } from "../pool-tools";
import { buildModelChangeUpdate, type ModelCatalog } from "./model-change-cleanup";
import type { RuntimePickerPool } from "./runtime-picker";

/**
 * Runtime and model editing shared by the properties panel and the General
 * settings form, so both write the same PATCH for the same change.
 */
export function useExecutionControls({
  agent,
  runtime,
  runtimes,
  currentUserId,
  update,
}: {
  agent: Agent;
  runtime: AgentRuntime | null;
  runtimes: AgentRuntime[];
  currentUserId: string | null;
  update: (data: Record<string, unknown>) => Promise<void>;
}) {
  const { t } = useT("agents");
  const pooled = agentPlacementMode(agent) === "pooled";
  const poolProvider = pooled ? agent.pool_provider || null : null;
  const poolProfileId = pooled ? agent.pool_runtime_profile_id || null : null;
  // A pooled agent has no runtime of its own. Its model catalog comes from an
  // online runtime with the same CLI that this user can read; with none,
  // discovery is off and the model can still be typed in.
  const discoveryRuntime = useMemo(
    () =>
      pooled
        ? poolDiscoveryRuntime(
            runtimes,
            { provider: poolProvider, profileId: poolProfileId },
            currentUserId,
          )
        : null,
    [pooled, runtimes, poolProvider, poolProfileId, currentUserId],
  );
  const modelRuntime = pooled ? discoveryRuntime : runtime;
  const profileRuntime = poolProfileId
    ? runtimes.find((r) => r.profile_id === poolProfileId) ?? null
    : null;
  const provider = pooled
    ? poolProvider ?? profileRuntime?.provider ?? ""
    : runtime?.provider ?? "";

  // A Qoder agent is bound to an agent in Qoder Cloud Agents, and the model lives there. Moving
  // between Qoder and any other runtime would need a different configuration
  // the server either rejects or the bridge refuses, so neither direction is
  // offered.
  const qoderRuntime = !pooled && runtime?.provider === "qoder_cloud";
  const isOnline = modelRuntime?.status === "online";
  const canReadRuntime =
    modelRuntime != null && isRuntimeUsableForUser(modelRuntime, currentUserId);
  const canDiscoverRuntimeModels = isOnline && canReadRuntime && !qoderRuntime;
  const modelRuntimeId = modelRuntime?.id ?? "";
  const runtimeOptions = useMemo(
    () =>
      qoderRuntime
        ? runtimes
        : runtimes.filter((r) => r.provider !== "qoder_cloud"),
    [qoderRuntime, runtimes],
  );

  // Same query the Thinking / Speed fields already use, so switching model
  // costs no extra request. `null` = not authoritative (offline runtime, still
  // loading, or discovery failed) and must not trigger any clearing.
  const modelsQuery = useQuery(
    runtimeModelsOptions(canDiscoverRuntimeModels ? modelRuntimeId : null),
  );
  const modelCatalog = useMemo<ModelCatalog>(
    () =>
      modelsQuery.isSuccess
        ? modelsQuery.data.supported
          ? modelsQuery.data.models
          : []
        : null,
    [modelsQuery.data, modelsQuery.isSuccess],
  );

  const changeModel = useCallback(
    (model: string) =>
      update(
        buildModelChangeUpdate({
          provider,
          model,
          thinkingLevel: agent.thinking_level ?? "",
          serviceTier: agent.service_tier ?? "",
          catalog: modelCatalog,
        }),
      ),
    [agent.service_tier, agent.thinking_level, modelCatalog, provider, update],
  );

  // Model, thinking level, and service tier are runtime/model native. Clear
  // them together so the new runtime resolves its own defaults instead of
  // inheriting incompatible tokens. A pooled agent has to say it is leaving
  // the pool; the server refuses a runtime for a pooled agent otherwise.
  const changeRuntime = useCallback(
    (runtimeId: string) =>
      update({
        ...(pooled ? { placement_mode: "bound" } : {}),
        runtime_id: runtimeId,
        model: "",
        thinking_level: "",
        service_tier: "",
      }),
    [pooled, update],
  );

  // Joining the pool, or switching the pool CLI. The model settings survive
  // only when the CLI stays the same.
  const changePool = useCallback(
    (nextProvider: string) =>
      update({
        placement_mode: "pooled",
        pool_provider: nextProvider,
        ...(nextProvider === provider
          ? {}
          : { model: "", thinking_level: "", service_tier: "" }),
      }),
    [provider, update],
  );

  const poolTools = useMemo(
    () => buildPoolToolOptions(runtimes, currentUserId),
    [runtimes, currentUserId],
  );
  const toolLabel = poolProvider
    ? providerDisplayName(poolProvider)
    : t(($) => $.pickers.pool_custom_tool);
  const pool: RuntimePickerPool | undefined = qoderRuntime
    ? undefined
    : {
        tools: poolTools,
        provider: poolProvider,
        pooled,
        toolLabel: pooled ? toolLabel : undefined,
        onSelect: changePool,
      };

  return {
    qoderRuntime,
    pooled,
    pool,
    /** The CLI this agent runs with, bound or pooled. */
    provider,
    /** The runtime whose models stand in for this agent's ("" when none). */
    modelRuntimeId,
    canDiscoverRuntimeModels,
    runtimeOptions,
    changeModel,
    changeRuntime,
    changePool,
  };
}
