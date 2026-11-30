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

const counts = { total: 5, processed: 0, succeeded: 0, failed: 0, skipped: 0, cancelled: 0, interrupted: 0, unconfirmed: 0, queued: 2, active: 3 };
function run(over: Partial<AgentUpgradeRun> = {}): AgentUpgradeRun {
  return {
    id: 47, target_version: "v26.12.1", state: "running", counts,
    slots: { limit: 8, holders: [
      { run_id: 47, node_uuid: "a", name: "gpu-a", phase: "transferring" },
      { run_id: 47, node_uuid: "b", name: "gpu-b", phase: "draining" },
      { run_id: 47, node_uuid: "c", name: "gpu-c", phase: "waiting_registration" },
    ] },
    ...over,
  };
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

test("several nodes in flight are shown together, and each queued node says what it waits for", async () => {
  serve(run(), [
    item("a", "transferring"), item("b", "draining"), item("c", "waiting_registration"),
    item("d", "queued", { wait: { code: "conflicts_with", run_id: 47, node_uuid: "a", name: "gpu-a" } }),
    item("e", "queued", { wait: { code: "slots_full" } }),
    item("f", "queued", { wait: { code: "own_attempt_held", run_id: 40, node_uuid: "f", name: "gpu-f" } }),
    item("g", "queued", { wait: { code: "first_node_pending", run_id: 47, node_uuid: "a", name: "gpu-a" } }),
  ]);
  mount();
  const drawer = await screen.findByRole("dialog", { name: i18n.t("nodes:batchUpgrade.runTitle", { id: 47 }) });
  const slots = await within(drawer).findByTestId("upgrade-slots");
  assert.ok(within(slots).getByText(i18n.t("nodes:batchUpgrade.slots", { count: 3, limit: 8 })));
  for (const name of ["gpu-a", "gpu-b", "gpu-c"]) assert.ok(within(slots).getByText(name), `${name} is shown holding a slot`);
  assert.equal(within(slots).getByText("gpu-b").closest("[title]")?.getAttribute("title"), k.phase.draining, "each holder names its stage on hover");
  const row = (name: string) => within(drawer).getAllByText(name).map((cell) => cell.closest("tr")).find(Boolean)!;
  assert.ok(within(row("gpu-d")).getByText(i18n.t("nodes:batchUpgrade.wait.conflicts_with", { name: "gpu-a" })));
  assert.ok(within(row("gpu-e")).getByText(k.wait.slots_full));
  assert.ok(within(row("gpu-f")).getByText(i18n.t("nodes:batchUpgrade.wait.own_attempt_held", { run: 40 })));
  assert.ok(within(row("gpu-g")).getByText(i18n.t("nodes:batchUpgrade.wait.first_node_pending", { name: "gpu-a" })), "a batch still on its first node says which node it waits for");
  assert.equal(within(row("gpu-a")).queryByText(k.wait.slots_full), null, "a node in flight waits for nothing");
  assert.equal(within(drawer).queryByText(/one at a time|逐台/), null, "nothing says the nodes go one by one");
});

test("an unknown wait code still reads as waiting, and no holder means no slot line", async () => {
  serve(run({ slots: { limit: 8, holders: [] }, counts: { ...counts, active: 0, queued: 1 } }), [item("x", "queued", { wait: { code: "from_a_newer_server" } })]);
  mount();
  const drawer = await screen.findByRole("dialog", { name: i18n.t("nodes:batchUpgrade.runTitle", { id: 47 }) });
  assert.ok(await within(drawer).findByText(k.wait.unknown));
  assert.equal(within(drawer).queryByTestId("upgrade-slots"), null);
});

test("an empty batch and a failed read render their states, and the filter is reachable by keyboard", async () => {
  serve(run({ slots: { limit: 8, holders: [] } }), []);
  const view = mount();
  const drawer = await screen.findByRole("dialog", { name: i18n.t("nodes:batchUpgrade.runTitle", { id: 47 }) });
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
