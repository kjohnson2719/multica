"use client";

import { PageHeader } from "../../layout/page-header";
import { useT } from "../../i18n";

export function PullsPage() {
  const { t } = useT("pulls");
  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <PageHeader>
        <h1 className="min-w-0 flex-1 truncate px-2 text-body font-medium">
          {t(($) => $.page.title)}
        </h1>
      </PageHeader>
    </div>
  );
}
