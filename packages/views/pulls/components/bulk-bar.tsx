"use client";

import { CircleCheck, ExternalLink, GitBranch, Hash, Link } from "@multica/ui/icons";
import { Button } from "@multica/ui/components/ui/button";
import type { PullItem } from "@multica/core/types";
import { useT } from "../../i18n";
import { CollectionBatchBar } from "../../layout/collection-list";
import { viewerDrafts, type PullActions } from "../use-pull-actions";

/** Floats over the list's foot while rows are checked. */
export function BulkBar({
  picked,
  viewer,
  actions,
  onClear,
}: {
  picked: PullItem[];
  viewer: string | null;
  actions: PullActions;
  onClear: () => void;
}) {
  const { t } = useT("pulls");
  const drafts = viewerDrafts(picked, viewer);
  return (
    <CollectionBatchBar count={picked.length} onClear={onClear}>
      <Button variant="ghost" size="sm" onClick={() => actions.open(picked)}>
        <ExternalLink />
        {t(($) => $.actions.open_tabs)}
      </Button>
      <Button variant="ghost" size="sm" onClick={() => actions.copySlackLinks(picked)}>
        <Hash />
        {t(($) => $.actions.copy_slack_bulk)}
      </Button>
      <Button variant="ghost" size="sm" onClick={() => actions.copyLinks(picked)}>
        <Link />
        {t(($) => $.actions.copy_links)}
      </Button>
      <Button variant="ghost" size="sm" onClick={() => actions.copyBranches(picked)}>
        <GitBranch />
        {t(($) => $.actions.branches)}
      </Button>
      {drafts.length > 0 && (
        <Button variant="ghost" size="sm" onClick={() => actions.open(drafts)}>
          <CircleCheck />
          {t(($) => $.actions.open_drafts, { count: drafts.length })}
        </Button>
      )}
    </CollectionBatchBar>
  );
}
