// @vitest-environment jsdom

import { beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { AgentRuntime } from "@multica/core/types";
import { I18nProvider } from "@multica/core/i18n/react";
import enCommon from "../../locales/en/common.json";
import enLayout from "../../locales/en/layout.json";
import enRuntimes from "../../locales/en/runtimes.json";

const TEST_RESOURCES = {
  en: { common: enCommon, layout: enLayout, runtimes: enRuntimes },
};

const flags = vi.hoisted(() => ({ pools: true }));
const mockUpdateRuntime = vi.hoisted(() => vi.fn());

vi.mock("@multica/core/config", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/config")>()),
  useFeatureEnabled: (key: string) => key === "agent_pools_v1" && flags.pools,
}));

vi.mock("@multica/core/hooks", () => ({
  useWorkspaceId: () => "ws-1",
}));

vi.mock("@multica/core/runtimes/mutations", () => ({
  useUpdateRuntime: () => ({
    mutateAsync: (args: { runtimeId: string; patch: Record<string, unknown> }) => {
      mockUpdateRuntime(args.runtimeId, args.patch);
      return Promise.resolve({});
    },
    isPending: false,
  }),
}));

vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn() } }));

import { RuntimePoolRoleSection, machinePoolRoleRuntime } from "./runtime-pool-role";

function makeRuntime(overrides: Partial<AgentRuntime> = {}): AgentRuntime {
  return {
    id: "rt-1",
    workspace_id: "ws-1",
    daemon_id: "daemon-1",
    name: "Claude (host.local)",
    runtime_mode: "local",
    provider: "claude",
    launch_header: "",
    status: "online",
    device_info: "host.local",
    metadata: {},
    owner_id: "user-me",
    visibility: "private",
    pool_role: "none",
    last_seen_at: "2026-12-11T00:00:00Z",
    created_at: "2026-12-01T00:00:00Z",
    updated_at: "2026-12-01T00:00:00Z",
    ...overrides,
  };
}

function renderSection(runtime: AgentRuntime, canEdit: boolean) {
  return render(
    <I18nProvider locale="en" resources={TEST_RESOURCES}>
      <RuntimePoolRoleSection runtime={runtime} canEdit={canEdit} />
    </I18nProvider>,
  );
}

describe("RuntimePoolRoleSection", () => {
  beforeEach(() => {
    cleanup();
    vi.clearAllMocks();
    flags.pools = true;
  });

  it("gives the owner a pool role select", () => {
    renderSection(makeRuntime(), true);
    expect(screen.getByText("Pool role")).toBeInTheDocument();
    expect(screen.getByRole("combobox", { name: "Pool role" })).toHaveTextContent("Not in pool");
  });

  it("renders nothing with the flag off", () => {
    flags.pools = false;
    const { container } = renderSection(makeRuntime({ pool_role: "team" }), true);
    expect(container).toBeEmptyDOMElement();
  });

  it("renders nothing for a runtime that cannot join the pool", () => {
    const cloud = renderSection(makeRuntime({ runtime_mode: "cloud" }), true);
    expect(cloud.container).toBeEmptyDOMElement();
    cleanup();
    const noMachine = renderSection(makeRuntime({ daemon_id: null }), true);
    expect(noMachine.container).toBeEmptyDOMElement();
  });

  it("shows other members a readout instead of a control", () => {
    renderSection(makeRuntime({ pool_role: "personal", owner_id: "user-other" }), false);
    expect(screen.queryByRole("combobox")).toBeNull();
    expect(screen.getByText("Personal: my runs only")).toBeInTheDocument();
  });

  it("saves the team role and states what it lends", async () => {
    const user = userEvent.setup();
    renderSection(makeRuntime(), true);
    expect(screen.queryByText(/its CLI login/)).toBeNull();

    await user.click(screen.getByRole("combobox", { name: "Pool role" }));
    await user.click(await screen.findByRole("option", { name: "Team server" }));

    expect(mockUpdateRuntime).toHaveBeenCalledWith("rt-1", { pool_role: "team" });
    expect(screen.getByText(/its CLI login/)).toBeInTheDocument();
  });

  it("re-applies the role already shown (repairs runtimes added since)", async () => {
    const user = userEvent.setup();
    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <RuntimePoolRoleSection runtime={makeRuntime({ pool_role: "team" })} canEdit machineLevel mixed />
      </I18nProvider>,
    );
    const select = screen.getByRole("combobox", { name: "Pool role" });
    expect(select).toHaveTextContent("Mixed");
    expect(screen.getByText(/have different roles/)).toBeInTheDocument();

    await user.click(select);
    await user.click(await screen.findByRole("option", { name: "Team server" }));

    expect(mockUpdateRuntime).toHaveBeenCalledWith("rt-1", { pool_role: "team" });
  });

  it("shows other members Mixed for a mixed machine", () => {
    render(
      <I18nProvider locale="en" resources={TEST_RESOURCES}>
        <RuntimePoolRoleSection runtime={makeRuntime({ pool_role: "team", owner_id: "user-other" })} canEdit={false} mixed />
      </I18nProvider>,
    );
    expect(screen.queryByRole("combobox")).toBeNull();
    expect(screen.getByText("Mixed")).toBeInTheDocument();
  });
});

describe("machinePoolRoleRuntime", () => {
  it("picks the viewer's own local runtime, else any machine runtime for the readout", () => {
    const mine = makeRuntime({ id: "mine" });
    const theirs = makeRuntime({ id: "theirs", owner_id: "user-other", pool_role: "team" });
    expect(machinePoolRoleRuntime([theirs, mine], "user-me")).toEqual({ runtime: mine, canEdit: true, mixed: false });
    expect(machinePoolRoleRuntime([theirs], "user-me")).toEqual({ runtime: theirs, canEdit: false, mixed: false });
    expect(machinePoolRoleRuntime([makeRuntime({ runtime_mode: "cloud" })], "user-me")).toBeNull();
  });

  it("flags a machine whose owner's runtimes disagree on the role", () => {
    const claude = makeRuntime({ id: "claude", pool_role: "team" });
    const codex = makeRuntime({ id: "codex", provider: "codex", pool_role: "none" });
    // Another member's runtime on the machine does not make the owner's mixed.
    const theirs = makeRuntime({ id: "theirs", owner_id: "user-other", pool_role: "none" });
    expect(machinePoolRoleRuntime([claude, codex], "user-me")?.mixed).toBe(true);
    expect(machinePoolRoleRuntime([claude, theirs], "user-me")?.mixed).toBe(false);
    expect(machinePoolRoleRuntime([claude, codex], "user-third")).toMatchObject({ canEdit: false, mixed: true });
  });
});
