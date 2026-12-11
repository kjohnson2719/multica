// @vitest-environment jsdom

import type { ReactNode } from "react";
import { cleanup } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { EMPTY_AGENT_DRAFT } from "@multica/core/agents";
import { configStore } from "@multica/core/config";
import { renderWithI18n } from "../../test/i18n";
import { ManualCreateAgentPage } from "./manual-create-agent-page";

const nav = vi.hoisted(() => ({
  pathname: "/acme/agents/new/manual",
  searchParams: new URLSearchParams(),
  push: vi.fn(),
  replace: vi.fn(),
}));

const flags = vi.hoisted(() => ({ pools: false }));
vi.mock("@multica/core/config", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@multica/core/config")>()),
  useFeatureEnabled: (key: string) => key === "agent_pools_v1" && flags.pools,
}));

vi.mock("@multica/core/api", () => ({ api: {} }));
vi.mock("@multica/core/hooks", () => ({ useWorkspaceId: () => "ws-test" }));
vi.mock("@multica/core/paths", () => ({
  useWorkspacePaths: () => ({
    newAgent: () => "/acme/agents/new",
    newAgentManual: () => "/acme/agents/new/manual",
  }),
}));
vi.mock("@multica/core/workspace/queries", () => ({
  agentListOptions: () => ({ queryKey: ["agents"], queryFn: () => [] }),
}));
vi.mock("../../navigation", () => ({
  useNavigation: () => nav,
  useBackOrReplace: () => vi.fn(),
}));
const formOptions = vi.hoisted(() => ({ last: undefined as unknown }));
vi.mock("./use-create-agent-form", () => ({
  useCreateAgentForm: (options: unknown) => {
    formOptions.last = options;
    return {
    draft: { ...EMPTY_AGENT_DRAFT, runtimeId: "rt-1" },
    setDraft: vi.fn(),
    runtimes: [],
    runtimesLoading: false,
    runtimesSettled: true,
    usableRuntimes: [],
    selectedRuntime: null,
    members: [],
    currentUserId: "user-1",
    draftReady: true,
    };
  },
}));
vi.mock("./use-create-agent-submit", () => ({
  useCreateAgentSubmit: () => ({
    creating: false,
    nameError: null,
    formError: null,
    clearNameError: vi.fn(),
    create: vi.fn(),
  }),
}));
vi.mock("./use-duplicate-draft-seed", () => ({ useDuplicateDraftSeed: () => {} }));
vi.mock("./use-manual-draft-sync", () => ({
  useManualDraftSync: () => {},
  clearManualDraftForOwner: vi.fn(),
}));
vi.mock("./agent-configuration-panel", () => ({ AgentConfigurationPanel: () => null }));
vi.mock("./create-agent-footer", () => ({ CreateAgentFooter: () => null }));
vi.mock("./create-shell", () => ({
  AgentCreateShell: ({ children }: { children: ReactNode }) => <>{children}</>,
  AgentCreateChip: ({ children }: { children: ReactNode }) => <>{children}</>,
}));

function mount() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const page = () => (
    <QueryClientProvider client={qc}>
      <ManualCreateAgentPage />
    </QueryClientProvider>
  );
  const view = renderWithI18n(page());
  return { refresh: () => view.rerender(page()) };
}

describe("ManualCreateAgentPage runtime guard", () => {
  beforeEach(() => {
    nav.pathname = "/acme/agents/new/manual";
    nav.searchParams = new URLSearchParams();
    nav.replace.mockClear();
    flags.pools = false;
    configStore.setState({ configStatus: "ready" });
  });
  afterEach(cleanup);

  it("sends a visit without a runtime back to step 1", () => {
    mount();
    expect(nav.replace).toHaveBeenCalledWith("/acme/agents/new");
  });

  it("stays put when a runtime is chosen", () => {
    nav.searchParams = new URLSearchParams("runtime=rt-1");
    mount();
    expect(nav.replace).not.toHaveBeenCalled();
  });

  it("stays put when step 1 chose the pool, only while pools are on", () => {
    nav.searchParams = new URLSearchParams("pool=claude");
    flags.pools = true;
    mount();
    expect(nav.replace).not.toHaveBeenCalled();
    cleanup();

    flags.pools = false;
    mount();
    expect(nav.replace).toHaveBeenCalledWith("/acme/agents/new?pool=claude");
  });

  // Cold load: flags arrive with the app config after the first render. A pool
  // link must not be treated as a missing runtime meanwhile.
  it("keeps a pool link while the flags load, then configures a pooled draft", () => {
    nav.searchParams = new URLSearchParams("pool=claude");
    configStore.setState({ configStatus: "loading" });
    const view = mount();
    expect(nav.replace).not.toHaveBeenCalled();

    flags.pools = true;
    configStore.setState({ configStatus: "ready" });
    view.refresh();
    expect(nav.replace).not.toHaveBeenCalled();
    expect(formOptions.last).toMatchObject({ pool: { provider: "claude" } });
  });

  it("sends a pool link back to step 1 with the pool kept once flags settle off", () => {
    nav.searchParams = new URLSearchParams("pool=claude");
    configStore.setState({ configStatus: "loading" });
    const view = mount();
    expect(nav.replace).not.toHaveBeenCalled();

    configStore.setState({ configStatus: "ready" });
    view.refresh();
    expect(nav.replace).toHaveBeenCalledWith("/acme/agents/new?pool=claude");
  });

  // Desktop: creating replaces the tab URL with the done page while this
  // route is still rendered.
  it("does not redirect once the location has moved to the done page", () => {
    nav.searchParams = new URLSearchParams("runtime=rt-1");
    const view = mount();
    nav.pathname = "/acme/agents/new/done/agent-1";
    nav.searchParams = new URLSearchParams();
    view.refresh();
    expect(nav.replace).not.toHaveBeenCalled();
  });
});
