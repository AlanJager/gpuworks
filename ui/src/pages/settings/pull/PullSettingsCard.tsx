import { useState } from "react";
import { Typography } from "antd";
import { TabItem, TabPanel, Tabs, TabsList } from "@/components/ui/tabs";
import { useTranslation } from "react-i18next";
import PullProxies from "./PullProxies";
import PullSourceRules from "./PullSourceRules";
import Credentials from "./Credentials";
import SyncGroups from "./SyncGroups";
import { HelpTip } from "../../../ui-kit/HelpTip";
import SettingsSection from "../SettingsSection";

/**
 * PullSettingsCard is where an operator says how nodes get images and models:
 * source rules, the proxies nodes go out through, sync groups (shared by
 * images and models) and credentials. A
 * deployment carries no source of its own; every node reads these when it
 * pulls (ADR 0048).
 */
const PULL_TABS = ["rules", "proxies", "groups", "credentials"] as const;

export default function PullSettingsCard() {
  const { t } = useTranslation("settings");
  const [tab, setTab] = useState<(typeof PULL_TABS)[number]>("rules");
  return (
    <SettingsSection id="pull-settings" title={t("pull.title")}>
      <Typography.Paragraph type="secondary">{t("pull.description")} <HelpTip content={t("pull.descriptionHelp")} /></Typography.Paragraph>
      {/* The kinds of pull setting are a smaller choice inside the card: pills, not underlined tabs. Only the open one is mounted. */}
      <Tabs value={tab} onValueChange={(value) => setTab(value as (typeof PULL_TABS)[number])} variant="pill" color="default">
        <TabsList aria-label={t("pull.title")} className="mb-3">
          {PULL_TABS.map((key) => <TabItem key={key} value={key} label={t(`pull.tabs.${key}`)} />)}
        </TabsList>
        <TabPanel value="rules">{tab === "rules" && <PullSourceRules />}</TabPanel>
        <TabPanel value="proxies">{tab === "proxies" && <PullProxies />}</TabPanel>
        <TabPanel value="groups">{tab === "groups" && <SyncGroups />}</TabPanel>
        <TabPanel value="credentials">{tab === "credentials" && <Credentials />}</TabPanel>
      </Tabs>
    </SettingsSection>
  );
}
