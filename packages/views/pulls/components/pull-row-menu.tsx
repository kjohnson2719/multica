"use client";

import {
  BookOpen,
  CircleCheck,
  Copy,
  ExternalLink,
  GitBranch,
  Hash,
  Link,
  User,
  Users,
} from "@multica/ui/icons";
import {
  ContextMenu,
  ContextMenuContent,
  ContextMenuItem,
  ContextMenuLabel,
  ContextMenuGroup,
  ContextMenuSeparator,
} from "@multica/ui/components/ui/context-menu";
import type { PullItem } from "@multica/core/types";
import { useT } from "../../i18n";
import type { usePointAnchor } from "../../common/point-menu";
import { viewerDrafts, type PullActions } from "../use-pull-actions";

/**
 * The right-click menu for a row. Acting on a checked row acts on every
 * checked row; acting on any other row acts on that row alone.
 */
export function PullRowMenu({
  open,
  anchor,
  onOpenChange,
  row,
  targets,
  viewer,
  actions,
  onShowRepo,
  onShowAuthor,
  onSelectAuthor,
}: {
  open: boolean;
  anchor: ReturnType<typeof usePointAnchor>;
  onOpenChange: (open: boolean, details: { reason: string }) => void;
  row: PullItem | null;
  targets: PullItem[];
  viewer: string | null;
  actions: PullActions;
  onShowRepo: (repo: string) => void;
  onShowAuthor: (author: string) => void;
  onSelectAuthor: (author: string) => void;
}) {
  const { t } = useT("pulls");
  const { t: tl } = useT("layout");
  const many = targets.length > 1;
  const drafts = viewerDrafts(targets, viewer);
  const single = !many ? row : null;

  return (
    <ContextMenu open={open && !!row} onOpenChange={onOpenChange}>
      <ContextMenuContent anchor={anchor} className="w-auto min-w-56">
        {row && (
          <>
            {many && (
              <ContextMenuGroup>
                <ContextMenuLabel>{tl(($) => $.collection.selected, { count: targets.length })}</ContextMenuLabel>
              </ContextMenuGroup>
            )}
            <ContextMenuItem onClick={() => actions.open(targets)}>
              <ExternalLink />
              {many
                ? t(($) => $.actions.open_count, { count: targets.length })
                : t(($) => $.actions.open)}
            </ContextMenuItem>
            {drafts.length > 0 && (
              <ContextMenuItem onClick={() => actions.open(drafts)}>
                <CircleCheck />
                {many
                  ? t(($) => $.actions.open_drafts, { count: drafts.length })
                  : t(($) => $.actions.ready_on_github)}
              </ContextMenuItem>
            )}
            <ContextMenuSeparator />
            <ContextMenuItem onClick={() => actions.copyLinks(targets)}>
              <Link />
              {many
                ? t(($) => $.actions.copy_link_count, { count: targets.length })
                : t(($) => $.actions.copy_link)}
            </ContextMenuItem>
            <ContextMenuItem onClick={() => actions.copySlackLinks(targets)}>
              <Hash />
              {many ? t(($) => $.actions.copy_slack_links) : t(($) => $.actions.copy_slack)}
            </ContextMenuItem>
            <ContextMenuItem onClick={() => actions.copyBranches(targets)}>
              <GitBranch />
              {many ? t(($) => $.actions.copy_branches) : t(($) => $.actions.copy_branch)}
            </ContextMenuItem>
            {single && (
              <ContextMenuItem onClick={() => actions.copyCheckout(single)}>
                <Copy />
                {t(($) => $.actions.copy_checkout)}
              </ContextMenuItem>
            )}
            <ContextMenuSeparator />
            {row.author && (
              <ContextMenuItem onClick={() => onSelectAuthor(row.author!)}>
                <Users />
                {t(($) => $.actions.select_by_author, { author: row.author })}
              </ContextMenuItem>
            )}
            <ContextMenuItem onClick={() => onShowRepo(row.repo)}>
              <BookOpen />
              {t(($) => $.actions.show_only_repo, { repo: row.repo })}
            </ContextMenuItem>
            {row.author && (
              <ContextMenuItem onClick={() => onShowAuthor(row.author!)}>
                <User />
                {t(($) => $.actions.show_only_author, { author: row.author })}
              </ContextMenuItem>
            )}
          </>
        )}
      </ContextMenuContent>
    </ContextMenu>
  );
}
