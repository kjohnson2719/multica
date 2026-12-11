"use client";

import { useMemo } from "react";
import { toast } from "sonner";
import type { PullItem } from "@multica/core/types";
import { useT } from "../i18n";
import { copyLinks, copyText, openInGitHub } from "./copy";

const same = (a: string | null, b: string | null) =>
  !!a && !!b && a.toLowerCase() === b.toLowerCase();

/** The viewer's own drafts among `prs`: the only ones "Open N drafts on GitHub" offers. */
export function viewerDrafts(prs: PullItem[], viewer: string | null): PullItem[] {
  return prs.filter((pr) => pr.draft && same(pr.author, viewer));
}

/**
 * The list's GitHub and copy actions, shared by the keyboard, the bulk bar and
 * the row menu. Each runs inside the user's click or key press, which the copy
 * event and new tabs both need.
 */
export function usePullActions() {
  const { t } = useT("pulls");
  return useMemo(() => {
    const copied = (promise: Promise<void>) =>
      promise.then(
        () => {
          toast.success(t(($) => $.toasts.copied));
        },
        () => {
          toast.error(t(($) => $.toasts.copy_failed));
        },
      );
    return {
      open(prs: PullItem[]) {
        const blocked = openInGitHub(prs);
        if (blocked > 0) {
          toast.warning(t(($) => $.toasts.popups_blocked, { refused: blocked, count: prs.length }));
        }
      },
      copyLinks: (prs: PullItem[]) => copied(copyText(prs.map((pr) => pr.url).join("\n"))),
      copySlackLinks: (prs: PullItem[]) => copied(copyLinks(prs)),
      copyBranches: (prs: PullItem[]) =>
        copied(copyText(prs.flatMap((pr) => (pr.head ? [pr.head] : [])).join("\n"))),
      copyCheckout: (pr: PullItem) =>
        copied(copyText(`gh pr checkout ${pr.number} -R ${pr.repo}`)),
    };
  }, [t]);
}

export type PullActions = ReturnType<typeof usePullActions>;
