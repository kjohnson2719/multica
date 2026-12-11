import { test, expect } from "@playwright/test";
import pg from "pg";
import { API_BASE, TestApiClient } from "./fixtures";
import { appRail } from "./helpers";

// Needs the servers started with the deployment flag on: FF_PR_HUB=true.
// Without it every hub route answers 404 and this spec skips. The list
// endpoint serves rows straight from pr_hub_pull_request, so seeding them is
// enough; no GitHub App is involved.
test("pull requests space: rail badge, views, repo scope, detail pane and insights", async ({ page, context }) => {
  test.setTimeout(120000);
  const api = new TestApiClient();
  const run = `${Date.now()}-${process.pid}`;
  const login = await api.login(`pulls-${run}@localhost`, "Pulls test");
  const workspace = await api.ensureWorkspace("Pulls", `pulls-${run}`);
  await api.markUserOnboarded();
  const probe = await fetch(`${API_BASE}/api/pull-requests`, {
    headers: { Authorization: `Bearer ${api.getToken()}`, "X-Workspace-ID": workspace.id },
  });
  test.skip(probe.status === 404, "The PR hub is off; start the servers with FF_PR_HUB=true.");
  const installationId = Math.floor(Date.now() / 1000) * 1000 + (process.pid % 1000);
  const db = new pg.Client(process.env.DATABASE_URL);
  try {
    await db.connect();
    await db.query(`UPDATE "user" SET github_login = 'octocat' WHERE id = $1`, [login.user.id]);
    await db.query(
      `INSERT INTO github_installation (workspace_id, installation_id, account_login, account_type)
       VALUES ($1, $2, 'acme', 'Organization')`,
      [workspace.id, installationId],
    );
    const seed = (
      repo: string,
      number: number,
      title: string,
      author: string,
      extra: { requested?: string[]; decision?: string | null; checks?: string; mergeable?: string; ageDays: number },
    ) =>
      db.query(
        `INSERT INTO pr_hub_pull_request
           (workspace_id, installation_id, repo_owner, repo_name, number, node_id, title, url, state,
            author_login, author_type, head_ref, base_ref, review_decision, check_status, mergeable,
            review_requests, gh_created_at, gh_updated_at)
         VALUES ($1, $2, 'acme', $3, $4, $5, $6, $7, 'open', $8, 'User', $9, 'main', $10, $11, $12, $13,
                 now() - make_interval(days => $14), now() - make_interval(days => $14))`,
        [
          workspace.id,
          installationId,
          repo,
          number,
          `node-${run}-${repo}-${number}`,
          title,
          `https://github.com/acme/${repo}/pull/${number}`,
          author,
          `feature/${number}`,
          extra.decision ?? null,
          extra.checks ?? "SUCCESS",
          extra.mergeable ?? "MERGEABLE",
          JSON.stringify((extra.requested ?? []).map((l) => ({ login: l }))),
          extra.ageDays,
        ],
      );
    // acme/api: one PR waiting on octocat's review, one unrelated.
    await seed("api", 11, "Add retry to the sync client", "hubot", { requested: ["octocat"], ageDays: 1 });
    await seed("api", 12, "Tidy the config loader", "hubot", { ageDays: 9 });
    // acme/web: octocat's own approved PR is ready to merge, one unrelated.
    await seed("web", 21, "Update the landing copy", "octocat", { decision: "APPROVED", ageDays: 2 });
    await seed("web", 22, "Bump the build toolchain", "hubot", { checks: "FAILURE", ageDays: 3 });

    await context.addInitScript((token) => {
      localStorage.setItem("multica_token", token!);
      localStorage.setItem("multica:chat:isOpen", "false");
    }, api.getToken());
    await page.setViewportSize({ width: 1440, height: 900 });
    await page.goto(`/${workspace.slug}/pulls`, { waitUntil: "domcontentloaded" });

    // The default view lists what needs the viewer; the rail carries the count.
    await expect(page.getByText("Add retry to the sync client").first()).toBeVisible({ timeout: 60000 });
    await expect(page.getByText("Update the landing copy").first()).toBeVisible();
    await expect(page.getByText("Tidy the config loader")).toHaveCount(0);
    const railItem = appRail(page).getByRole("link", { name: /Pull requests|PRs/ });
    await expect(railItem).toBeVisible();
    await expect(railItem.getByText("2", { exact: true })).toBeVisible();

    // Everyone lists all four; a repo scopes it to two and shows a header chip.
    await page.getByRole("link", { name: /^Everyone/ }).first().click();
    await expect(page).toHaveURL(/view=everyone/);
    await expect(page.getByText("Tidy the config loader").first()).toBeVisible();
    const rows = page.getByRole("group", { name: "Pull requests" }).getByRole("checkbox");
    await expect(rows).toHaveCount(4);
    await page.getByRole("link", { name: /acme\/api/ }).first().click();
    await expect(page).toHaveURL(/repo=acme%2Fapi/);
    const heading = page.getByRole("heading", { level: 1 });
    await expect(heading).toContainText("Everyone");
    await expect(rows).toHaveCount(2);
    await expect(page.getByRole("button", { name: "Show all repos" })).toBeVisible();
    await expect(page.getByText("Update the landing copy")).toHaveCount(0);

    // A row opens the detail pane with the GitHub link.
    await page.getByText("Add retry to the sync client").first().click();
    await expect(page).toHaveURL(/pr=acme%2Fapi%2311/);
    await expect(page.getByRole("button", { name: "Open in GitHub" })).toBeVisible();

    // Insights shows the headline tiles.
    await page.goto(`/${workspace.slug}/pulls?view=insights`, { waitUntil: "domcontentloaded" });
    const headline = page.getByLabel("Headline numbers");
    await expect(headline).toBeVisible({ timeout: 30000 });
    await expect(headline.getByText("Open pull requests")).toBeVisible();
    await expect(headline.getByText("Median time to first review")).toBeVisible();
    await expect(headline.getByText("Merged this week")).toBeVisible();
    await expect(headline.getByText("Open longer than a week")).toBeVisible();
  } finally {
    try {
      await db.query(`DELETE FROM pr_hub_pull_request WHERE workspace_id = $1`, [workspace.id]);
      await db.query(`DELETE FROM github_installation WHERE workspace_id = $1`, [workspace.id]);
    } finally {
      try {
        await db.end();
      } finally {
        await api.deleteWorkspace();
      }
    }
  }
});
