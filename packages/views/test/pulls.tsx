import { useMemo, useState, type ReactNode } from "react";
import { vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import type { PullItem } from "@multica/core/types";
import { NavigationProvider, type NavigationAdapter } from "../navigation";
import { renderWithI18n } from "./i18n";
import { PullsPage } from "../pulls/components/pulls-page";

// Shared by the page-level pulls tests. Each test file still declares its own
// vi.mock calls, which vitest hoists per file.

export const DAY = 86_400_000;
export const iso = (daysAgo: number) => new Date(Date.now() - daysAgo * DAY).toISOString();

export function pullFixture(overrides: Partial<PullItem>): PullItem {
  return {
    repo: "acme/api",
    number: 1,
    title: "A change",
    url: "https://github.com/acme/api/pull/1",
    state: "open",
    draft: false,
    author: "someone",
    author_type: "User",
    agent_name: null,
    head: "feature",
    head_sha: null,
    base: "main",
    created_at: iso(2),
    updated_at: iso(1),
    review_decision: null,
    check_status: null,
    mergeable: null,
    additions: 1,
    deletions: 1,
    changed_files: 1,
    review_requests: [],
    reviews: [],
    linked_issues: [],
    repo_in_workspace: true,
    ...overrides,
  };
}

/**
 * jsdom has no layout, so recharts' ResponsiveContainer measures 0x0, warns,
 * and draws nothing. Give the chart containers a size; everything else keeps
 * jsdom's empty rect. Returns the restore function.
 */
export function sizeCharts(width = 600, height = 240): () => void {
  const original = HTMLElement.prototype.getBoundingClientRect;
  const spy = vi
    .spyOn(HTMLElement.prototype, "getBoundingClientRect")
    .mockImplementation(function (this: HTMLElement) {
      return this.parentElement?.dataset.slot === "chart"
        ? new DOMRect(0, 0, width, height)
        : original.call(this);
    });
  return () => spy.mockRestore();
}

/** A navigation adapter whose URL follows push and replace, like the real routers. */
function MemoryNavigation({
  initial,
  onUrl,
  children,
}: {
  initial: string;
  onUrl: (url: URL) => void;
  children: ReactNode;
}) {
  const [url, setUrl] = useState(() => new URL(initial, "https://example.test"));
  onUrl(url);
  const adapter = useMemo<NavigationAdapter>(() => {
    const go = (path: string) => setUrl(new URL(path, "https://example.test"));
    return {
      pathname: url.pathname,
      searchParams: url.searchParams,
      hash: "",
      push: go,
      replace: go,
      back: vi.fn(),
      getShareableUrl: (p) => p,
    };
  }, [url]);
  return <NavigationProvider value={adapter}>{children}</NavigationProvider>;
}

/** Renders the page at `path`; `params()` reads the current URL's query. */
export function mountPullsPage(path: string): { params: () => URLSearchParams } {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  let current = new URL(path, "https://example.test");
  renderWithI18n(
    <QueryClientProvider client={client}>
      <MemoryNavigation initial={path} onUrl={(url) => (current = url)}>
        <PullsPage />
      </MemoryNavigation>
    </QueryClientProvider>,
  );
  return { params: () => current.searchParams };
}
