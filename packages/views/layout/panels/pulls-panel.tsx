"use client";

import { useT } from "../../i18n";
import { PanelHeader } from "../panel-nav";

export function PullsPanel() {
  const { t } = useT("layout");
  return <PanelHeader title={t(($) => $.nav.pulls)} />;
}
