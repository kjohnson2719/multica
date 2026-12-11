"use client";

import { useState, type ReactNode } from "react";
import { CircleDot, Link2, Search, User } from "@multica/ui/icons";
import { cn } from "@multica/ui/lib/utils";
import { Button } from "@multica/ui/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuGroup,
  DropdownMenuLabel,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@multica/ui/components/ui/dropdown-menu";
import {
  InputGroup,
  InputGroupAddon,
  InputGroupInput,
} from "@multica/ui/components/ui/input-group";
import { GROUP_ORDER, STATUSES } from "@multica/core/pulls/logic";
import { useT } from "../../i18n";
import { PAGE_GUTTER } from "../../layout/page-header";
import type { PullsUrlState } from "../use-pulls-url-state";

const ANY = "";
const AGENTS = "@agents";

interface Option {
  value: string;
  label: string;
}

/** A filter dimension: dashed while unset, "Label: value" once set. */
function FilterChip({
  icon,
  label,
  anyLabel,
  value,
  options,
  sections,
  onChange,
}: {
  icon: ReactNode;
  label: string;
  anyLabel: string;
  value: string | null;
  options: Option[];
  /** Further labelled option groups below the main ones. */
  sections?: { label: string; options: Option[] }[];
  onChange: (value: string | null) => void;
}) {
  const { t } = useT("pulls");
  const all = [...options, ...(sections ?? []).flatMap((s) => s.options)];
  const chosen = value ? all.find((o) => o.value === value)?.label ?? value : null;
  const item = (option: Option) => (
    <DropdownMenuRadioItem key={option.value} value={option.value}>
      {option.label}
    </DropdownMenuRadioItem>
  );
  return (
    <DropdownMenu>
      <DropdownMenuTrigger
        render={
          <Button
            variant="outline"
            size="xs"
            className={cn("max-w-56", !chosen && "border-dashed text-muted-foreground")}
          />
        }
      >
        {icon}
        <span className="truncate">
          {chosen ? t(($) => $.filters.chip, { label, value: chosen }) : label}
        </span>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="start" className="w-auto min-w-48">
        <DropdownMenuRadioGroup
          value={value ?? ANY}
          onValueChange={(next) => onChange(next === ANY ? null : String(next))}
        >
          <DropdownMenuRadioItem value={ANY}>{anyLabel}</DropdownMenuRadioItem>
          {options.map(item)}
          {sections?.map((section) => (
            <DropdownMenuGroup key={section.label}>
              <DropdownMenuSeparator />
              <DropdownMenuLabel>{section.label}</DropdownMenuLabel>
              {section.options.map(item)}
            </DropdownMenuGroup>
          ))}
        </DropdownMenuRadioGroup>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

/** Free-text search: typing stays local and each change is written to the URL. */
function SearchBox({ value, onChange }: { value: string; onChange: (q: string) => void }) {
  const { t } = useT("pulls");
  const [text, setText] = useState(value);
  const [seen, setSeen] = useState(value);
  // Follow the URL when something else changes it (Clear, a saved view).
  if (value !== seen) {
    setSeen(value);
    setText(value);
  }
  return (
    <InputGroup className="h-7 w-56 min-w-36 shrink">
      <InputGroupAddon>
        <Search className="size-3.5" />
      </InputGroupAddon>
      <InputGroupInput
        type="search"
        value={text}
        placeholder={t(($) => $.filters.search_placeholder)}
        aria-label={t(($) => $.filters.search_label)}
        className="h-7 text-caption"
        onChange={(event) => {
          setText(event.target.value);
          onChange(event.target.value);
        }}
      />
    </InputGroup>
  );
}

const GROUP_MODES = ["status", "repo", "none"] as const;

/** Author, status, issue and search filters, Clear, and the Group switch. */
export function FilterBar({
  state,
  authors,
  viewer,
  onChange,
}: {
  state: PullsUrlState;
  /** Logins of the PR authors in this list, sorted. */
  authors: string[];
  viewer: string | null;
  onChange: (patch: Partial<PullsUrlState>) => void;
}) {
  const { t } = useT("pulls");
  const filtered = !!(state.author || state.status || state.issue || state.q);
  const groupLabel = (mode: (typeof GROUP_MODES)[number]) =>
    mode === "status"
      ? t(($) => $.filters.group_status)
      : mode === "repo"
        ? t(($) => $.filters.group_repo)
        : t(($) => $.filters.group_none);

  const isViewer = (login: string) => !!viewer && login.toLowerCase() === viewer.toLowerCase();
  const people = [...authors].sort((a, b) => Number(isViewer(b)) - Number(isViewer(a)));

  return (
    <div className={cn("flex shrink-0 flex-wrap items-center gap-1.5 py-2", PAGE_GUTTER)}>
      <FilterChip
        icon={<User className="size-3.5" />}
        label={t(($) => $.filters.author)}
        anyLabel={t(($) => $.filters.anyone)}
        value={state.author}
        options={[
          { value: AGENTS, label: t(($) => $.filters.any_agent) },
          ...people.map((login) => ({
            value: login,
            label: isViewer(login) ? t(($) => $.filters.you, { login }) : login,
          })),
        ]}
        onChange={(author) => onChange({ author })}
      />
      <FilterChip
        icon={<CircleDot className="size-3.5" />}
        label={t(($) => $.filters.status)}
        anyLabel={t(($) => $.filters.any_status)}
        value={state.status}
        options={STATUSES.map((status) => ({ value: status, label: t(($) => $.statuses[status]) }))}
        sections={[
          {
            label: t(($) => $.filters.groups),
            options: GROUP_ORDER.map((group) => ({
              value: `group:${group}`,
              label: t(($) => $.groups[group]),
            })),
          },
        ]}
        onChange={(status) => onChange({ status })}
      />
      <FilterChip
        icon={<Link2 className="size-3.5" />}
        label={t(($) => $.filters.issue)}
        anyLabel={t(($) => $.filters.linked_or_not)}
        value={state.issue}
        options={[
          { value: "linked", label: t(($) => $.filters.linked) },
          { value: "unlinked", label: t(($) => $.filters.unlinked) },
        ]}
        onChange={(issue) =>
          onChange({ issue: issue === "linked" || issue === "unlinked" ? issue : null })
        }
      />
      <SearchBox value={state.q} onChange={(q) => onChange({ q })} />
      {filtered && (
        <Button
          variant="ghost"
          size="xs"
          className="text-muted-foreground"
          onClick={() => onChange({ author: null, status: null, issue: null, q: "" })}
        >
          {t(($) => $.filters.clear)}
        </Button>
      )}
      <div className="ml-auto flex items-center gap-1.5 text-caption text-muted-foreground">
        <span>{t(($) => $.filters.group_by)}</span>
        <div
          role="group"
          aria-label={t(($) => $.filters.group_by)}
          className="flex items-center rounded-md bg-muted p-0.5"
        >
          {GROUP_MODES.map((mode) => (
            <button
              key={mode}
              type="button"
              aria-pressed={state.group === mode}
              onClick={() => onChange({ group: mode })}
              className="h-6 rounded-sm px-2 text-caption text-muted-foreground outline-none transition-colors hover:text-foreground focus-visible:outline-2 focus-visible:outline-solid focus-visible:outline-ring aria-pressed:bg-background aria-pressed:text-foreground aria-pressed:shadow-surface"
            >
              {groupLabel(mode)}
            </button>
          ))}
        </div>
      </div>
    </div>
  );
}
