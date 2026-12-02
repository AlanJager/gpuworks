import assert from "node:assert/strict";
import { after, afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n, dom } from "./helpers/dom.ts";
import type { AgentUpgradeItem, AgentUpgradeRun } from "../src/agentUpgradesTypes";

const { i18n, locale } = await createI18n(["nodes"]);
const k = locale.nodes.batchUpgrade;
class Events {
  addEventListener() {}
  removeEventListener() {}
  close() {}
}
Object.defineProperty(globalThis, "EventSource", { value: Events, configurable: true });
const { cleanup, render, screen, within } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { api } = await import("../src/api.ts");
const { default: UpgradeRunDrawer } = await import("../src/components/agentUpgrades/UpgradeRunDrawer.tsx");
const originals = { agentUpgradeRun: api.agentUpgradeRun, agentUpgradeItems: api.agentUpgradeItems };
afterEach(() => { cleanup(); Object.assign(api, originals); });
after(() => dom.window.close());

const counts = { total: 7, processed: 0, succeeded: 0, failed: 0, skipped: 0, cancelled: 0, interrupted: 0, unconfirmed: 0, queued: 5, active: 2 };
function run(over: Partial<AgentUpgradeRun> = {}): AgentUpgradeRun {
  return { id: 47, target_version: "v26.12.1", state: "running", counts, slots: { limit: 8, in_use: 3 }, ...over };
}
function item(uuid: string, phase: string, over: Partial<AgentUpgradeItem> = {}): AgentUpgradeItem {
  return { run_id: 47, node_uuid: uuid, name: `gpu-${uuid}`, from_version: "v26.12.0", target_version: "v26.12.1", current_version: "v26.12.0", phase, ...over };
}
function serve(value: AgentUpgradeRun | Error, items: AgentUpgradeItem[] = []) {
  api.agentUpgradeRun = async () => { if (value instanceof Error) throw value; return value; };
  api.agentUpgradeItems = async (_id, page = 1, size = 10) => ({ items: items.slice((page - 1) * size, page * size), total: items.length, page, page_size: size });
}
function mount() {
  return render(<I18nextProvider i18n={i18n}><UpgradeRunDrawer runID={47} isAdmin onClose={() => {}} onContinue={() => {}} onChanged={() => {}} /></I18nextProvider>);
}
const drawerName = () => i18n.t("nodes:batchUpgrade.runTitle", { id: 47 });

test("the drawer says how many of the platform's slots are in use, and each queued node's reason in the server's words", async () => {
  serve(run(), [
    item("a", "transferring"), item("b", "draining"),
    item("c", "queued", { wait: { code: "conflicts_with", run_id: 47, node_uuid: "a", name: "gpu-a" } }),
    item("d", "queued", { wait: { code: "slots_full" } }),
    item("e", "queued", { wait: { code: "own_attempt_held", run_id: 40, node_uuid: "e", name: "gpu-e" } }),
    item("f", "queued", { wait: { code: "first_node_pending", run_id: 47, node_uuid: "a", name: "gpu-a" } }),
    item("g", "queued", { wait: { code: "first_node_pending" } }),
  ]);
  mount();
  const drawer = await screen.findByRole("dialog", { name: drawerName() });
  assert.ok(await within(drawer).findByText(i18n.t("nodes:batchUpgrade.slots", { inUse: 3, limit: 8 })));
  const row = (name: string) => within(drawer).getByText(name).closest("tr")!;
  assert.ok(within(row("gpu-c")).getByText(i18n.t("nodes:batchUpgrade.wait.conflicts_with", { name: "gpu-a" })));
  assert.ok(within(row("gpu-d")).getByText(k.wait.slots_full));
  assert.ok(within(row("gpu-e")).getByText(i18n.t("nodes:batchUpgrade.wait.own_attempt_held", { run: 40 })));
  assert.ok(within(row("gpu-f")).getByText(i18n.t("nodes:batchUpgrade.wait.first_node_pending", { name: "gpu-a" })));
  assert.ok(within(row("gpu-g")).getByText(k.wait.first_node_pending_none), "a first-node wait that names no node reads as such");
  assert.equal(within(row("gpu-a")).queryByText(k.wait.slots_full), null, "a node in flight waits for nothing");
  assert.equal(within(drawer).queryByText(/one at a time|逐台/), null, "nothing says the nodes go one by one");
});

test("an unknown wait code still reads as waiting, and a finished batch shows no slot line", async () => {
  serve(run({ state: "finished", counts: { ...counts, queued: 0, active: 0, processed: 7, succeeded: 6, skipped: 1 } }), [item("x", "queued", { wait: { code: "from_a_newer_server" } })]);
  mount();
  const drawer = await screen.findByRole("dialog", { name: drawerName() });
  assert.ok(await within(drawer).findByText(k.wait.unknown));
  assert.equal(within(drawer).queryByText(i18n.t("nodes:batchUpgrade.slots", { inUse: 3, limit: 8 })), null);
});

test("an empty batch and a failed read render their states, and the filter is reachable by keyboard", async () => {
  serve(run(), []);
  const view = mount();
  const drawer = await screen.findByRole("dialog", { name: drawerName() });
  assert.ok(await within(drawer).findByText(k.noItems));
  const user = userEvent.setup();
  const filter = within(drawer).getByRole("combobox", { name: k.filter });
  filter.focus();
  await user.keyboard("{Enter}");
  assert.ok(await screen.findByRole("option", { name: k.phase.queued }));
  view.unmount();
  serve(new Error("batch read failed"));
  mount();
  assert.ok(await screen.findByText("batch read failed"));
});
