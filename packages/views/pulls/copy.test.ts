import { afterEach, describe, expect, it, vi } from "vitest";
import { copyText, openInGitHub, prLinks } from "./copy";

const PR = {
  repo: "acme/api",
  number: 12,
  title: "Fix <script> & \"quotes\"",
  url: "https://github.com/acme/api/pull/12",
};

afterEach(() => {
  vi.restoreAllMocks();
  Reflect.deleteProperty(document, "execCommand");
  Reflect.deleteProperty(window, "desktopAPI");
});

describe("prLinks", () => {
  it("escapes titles in HTML and writes one bullet line per PR", () => {
    const other = { ...PR, repo: "acme/web", number: 3, title: "Docs", url: "https://github.com/acme/web/pull/3" };
    const { text, html } = prLinks([PR, other]);
    expect(text).toBe(
      "• Fix <script> & \"quotes\" (api #12) https://github.com/acme/api/pull/12\n" +
        "• Docs (web #3) https://github.com/acme/web/pull/3",
    );
    expect(html).toContain("Fix &lt;script&gt; &amp; &quot;quotes&quot;");
    expect(html).not.toContain("<script>");
    expect(html).toBe(
      '<ul><li><a href="https://github.com/acme/api/pull/12">Fix &lt;script&gt; &amp; &quot;quotes&quot;</a> (api #12)</li>' +
        '<li><a href="https://github.com/acme/web/pull/3">Docs</a> (web #3)</li></ul>',
    );
  });
});

describe("copyText", () => {
  it("fills the copy event with plain text and HTML", async () => {
    const data = new Map<string, string>();
    Object.defineProperty(document, "execCommand", {
      configurable: true,
      value: () => {
        const event = new Event("copy", { cancelable: true });
        Object.defineProperty(event, "clipboardData", {
          value: { setData: (type: string, value: string) => data.set(type, value) },
        });
        document.dispatchEvent(event);
        return true;
      },
    });
    await copyText("plain", "<b>rich</b>");
    expect(data.get("text/plain")).toBe("plain");
    expect(data.get("text/html")).toBe("<b>rich</b>");
  });

  it("falls back to the Clipboard API when the copy event does not fire", async () => {
    Object.defineProperty(document, "execCommand", { configurable: true, value: () => false });
    const write = vi.fn().mockResolvedValue(undefined);
    const writeText = vi.fn().mockResolvedValue(undefined);
    vi.stubGlobal("navigator", { ...navigator, clipboard: { write, writeText } });
    await copyText("plain");
    expect(writeText).toHaveBeenCalledWith("plain");
    vi.unstubAllGlobals();
  });
});

describe("openInGitHub", () => {
  it("counts the tabs the browser blocked", () => {
    const tab = { opener: {} as unknown };
    const open = vi.spyOn(window, "open").mockReturnValueOnce(tab as Window).mockReturnValueOnce(null);
    expect(openInGitHub([PR, { ...PR, number: 13 }])).toBe(1);
    expect(open).toHaveBeenCalledWith(PR.url, "_blank");
    expect(tab.opener).toBeNull();
  });

  it("skips URLs that are not http(s) without counting them as blocked", () => {
    const open = vi.spyOn(window, "open").mockReturnValue({ opener: null } as Window);
    const unsafe = [
      { ...PR, number: 13, url: "javascript:alert(1)" },
      { ...PR, number: 14, url: "data:text/html,hi" },
    ];
    expect(openInGitHub([...unsafe, { ...PR, url: "HTTPS://github.com/acme/api/pull/12" }])).toBe(0);
    expect(open).toHaveBeenCalledTimes(1);
    expect(open).toHaveBeenCalledWith("HTTPS://github.com/acme/api/pull/12", "_blank");
  });

  it("hands every URL to the desktop shell and blocks none", () => {
    const openExternal = vi.fn();
    Object.defineProperty(window, "desktopAPI", { configurable: true, value: { openExternal } });
    const open = vi.spyOn(window, "open");
    expect(openInGitHub([PR, { ...PR, number: 13, url: "https://github.com/acme/api/pull/13" }])).toBe(0);
    expect(openExternal).toHaveBeenCalledTimes(2);
    expect(open).not.toHaveBeenCalled();
  });
});
