import { openExternal } from "../platform/open-external";

/** The fields a copied or opened PR needs. */
export interface LinkablePull {
  repo: string;
  number: number;
  title: string;
  url: string;
}

/** A PR's key in selection state and in the `pr` URL param: `owner/repo#n`. */
export const prKey = (pr: { repo: string; number: number }) => `${pr.repo}#${pr.number}`;

const ESCAPES: Record<string, string> = { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;" };
const escape = (text: string) => text.replace(/[&<>"]/g, (char) => ESCAPES[char] ?? char);
const repoName = (repo: string) => repo.slice(repo.lastIndexOf("/") + 1);

/**
 * The PRs as a bulleted list: HTML that Slack pastes as titled links, and
 * plain text for everything else.
 */
export function prLinks(prs: LinkablePull[]): { text: string; html: string } {
  const text = prs
    .map((pr) => `• ${pr.title} (${repoName(pr.repo)} #${pr.number}) ${pr.url}`)
    .join("\n");
  const html =
    "<ul>" +
    prs
      .map(
        (pr) =>
          `<li><a href="${escape(pr.url)}">${escape(pr.title)}</a> (${escape(repoName(pr.repo))} #${pr.number})</li>`,
      )
      .join("") +
    "</ul>";
  return { text, html };
}

/** Copies through the copy event, which needs no clipboard permission. Must run inside the user's gesture. */
function copyWithCommand(text: string, html?: string): boolean {
  if (typeof document.execCommand !== "function") return false;
  let copied = false;
  const fill = (event: ClipboardEvent) => {
    if (!event.clipboardData) return;
    event.clipboardData.setData("text/plain", text);
    if (html !== undefined) event.clipboardData.setData("text/html", html);
    event.preventDefault();
    copied = true;
  };
  document.addEventListener("copy", fill, { once: true });
  try {
    document.execCommand("copy");
  } catch {
    // Treated as not copied; the Clipboard API below gets a turn.
  } finally {
    document.removeEventListener("copy", fill);
  }
  return copied;
}

/**
 * Copies plain text, plus HTML when given. Call it straight from the click,
 * key or menu handler: the copy event goes first, while the gesture still
 * counts, because it works where clipboard permission is denied (embedded
 * browsers). The Clipboard API is the fallback for browsers that dropped
 * `execCommand`.
 */
export async function copyText(text: string, html?: string): Promise<void> {
  if (copyWithCommand(text, html)) return;
  if (html !== undefined && typeof ClipboardItem !== "undefined") {
    await navigator.clipboard.write([
      new ClipboardItem({
        "text/plain": new Blob([text], { type: "text/plain" }),
        "text/html": new Blob([html], { type: "text/html" }),
      }),
    ]);
    return;
  }
  await navigator.clipboard.writeText(text);
}

/** The PRs as Slack-ready titled links (see prLinks). */
export function copyLinks(prs: LinkablePull[]): Promise<void> {
  const { text, html } = prLinks(prs);
  return copyText(text, html);
}

const WEB_URL = /^https?:/i;

function hasDesktopShell(): boolean {
  const desktopAPI = (window as unknown as { desktopAPI?: { openExternal?: unknown } }).desktopAPI;
  return typeof desktopAPI?.openExternal === "function";
}

/**
 * Opens each PR on GitHub and returns how many tabs the browser blocked.
 *
 * Desktop hands every URL to the system browser through `openExternal`. On
 * web, `openExternal` passes `noopener`, which makes `window.open` return null
 * whether or not the tab opened, so blocked pop-ups could not be counted
 * through it; the web branch opens the tab itself and cuts `opener` instead.
 * Browsers let a page open one tab per click unless pop-ups are allowed.
 */
export function openInGitHub(prs: LinkablePull[]): number {
  if (typeof window === "undefined") return 0;
  // Only web links: a URL with another scheme is skipped, not counted as blocked.
  const links = prs.filter((pr) => WEB_URL.test(pr.url));
  if (hasDesktopShell()) {
    for (const pr of links) openExternal(pr.url);
    return 0;
  }
  let blocked = 0;
  for (const pr of links) {
    const tab = window.open(pr.url, "_blank");
    if (tab) tab.opener = null;
    else blocked++;
  }
  return blocked;
}
