import assert from "node:assert/strict";
import { after, afterEach, beforeEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n, dom } from "./helpers/dom.ts";
import { list } from "./helpers/listPage.ts";
import type { DeploymentListItem, DeploymentPage, ListQuery } from "../src/api";

const { i18n, locale } = await createI18n(["deployments"]);
const batch = locale.deployments.batch;
const tt = (key: string, options?: Record<string, unknown>) => i18n.t(key, options);
class Events { addEventListener() {} removeEventListener() {} close() {} }
Object.defineProperty(globalThis, "EventSource", { value: Events, configurable: true });
Object.defineProperty(globalThis, "localStorage", { value: dom.window.localStorage, configurable: true });

const { MemoryRouter } = await import("react-router-dom");
const { act, cleanup, render, screen, waitFor, within } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { api } = await import("../src/api.ts");
const { FeedbackHost, message } = await import("../src/ui-kit/feedback");
const { default: DeploymentsPage } = await import("../src/pages/DeploymentsPage.tsx");

// 25 deployments, newest first, so the list has a second page.
const fleet: DeploymentListItem[] = Array.from({ length: 25 }, (_, i) => {
  const id = 25 - i;
  return {
    id, name: `svc-${id}`, model_id: 1, model_name: "org/model", served_name: `api-${id}`, runtime_nodes: [],
    engine: "vllm", node_uuid: "node-1", node_name: "gpu3", desired_state: "active", runtime_state: "running",
    sleepable: false, replicas: 1, ready_replicas: 1, template_deviated: false, created_at: "2026-10-03T00:00:00Z", operations: [],
  };
});

// The answers are the server's own (internal/server/api/deployments.go and
// deployments_lifecycle.go): stop 200 {"status":"stopping"}, delete 202
// {"status":"deleting"} or, forced, 200 {"status":"deleted"}; a deployment
// that is gone 404 with the generic NOT_FOUND code; a refusal 409 with its
// code, its params and the English fallback in "error".
const gone = { status: 404, body: { error: "not found", code: "NOT_FOUND" } };
const deleting = { status: 409, body: { error: "the deployment is being deleted", code: "DEPLOYMENT_DELETING" } };
type Answer = { status: number; body: unknown };
let sent: Array<{ method: string; path: string; body?: unknown }> = [];
let answers: Record<string, Answer> = {};
// While set, every order's answer waits for it.
let hold: Promise<void> | null = null;
const originals = { deploymentsPage: api.deploymentsPage, routingPolicies: api.routingPolicies };
const originalFetch = globalThis.fetch;
beforeEach(() => {
  localStorage.clear();
  sent = []; answers = {}; hold = null;
  api.routingPolicies = async () => list([]);
  api.deploymentsPage = async (query: ListQuery): Promise<DeploymentPage> => {
    const start = (query.page - 1) * query.page_size;
    return { node_options: [], items: fleet.slice(start, start + query.page_size), page: query.page, page_size: query.page_size, total: fleet.length };
  };
  // The orders go through the real client: method, path and body are what
  // the server reads.
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = new URL(String(input), "http://localhost/");
    if (!url.pathname.startsWith("/api/v1/deployments/")) return originalFetch(input, init);
    const path = url.pathname + url.search;
    sent.push({ method: init?.method ?? "GET", path, ...(init?.body ? { body: JSON.parse(String(init.body)) } : {}) });
    if (hold) await hold;
    const answer = answers[`${init?.method} ${path}`] ?? { status: 200, body: { status: "ok" } };
    return new Response(JSON.stringify(answer.body), { status: answer.status, headers: { "Content-Type": "application/json" } });
  }) as typeof fetch;
});
afterEach(async () => {
  await act(async () => { message.destroy(); cleanup(); });
  Object.assign(api, originals);
  globalThis.fetch = originalFetch;
});
after(() => dom.window.close());

function renderPage() {
  render(<I18nextProvider i18n={i18n}><FeedbackHost /><MemoryRouter initialEntries={["/deployments"]}><DeploymentsPage /></MemoryRouter></I18nextProvider>);
}

const checkbox = (name: string) => screen.getByRole("checkbox", { name: tt("deployments:batch.selectDeployment", { name }) });

async function select(user: ReturnType<typeof userEvent.setup>, names: string[]) {
  await screen.findByText(names[0]);
  for (const name of names) await user.click(checkbox(name));
  return screen.getByRole("group", { name: batch.aria });
}

test("checked deployments are stopped one by one, and every one that did not stop says why", async () => {
  renderPage();
  const user = userEvent.setup();
  await screen.findByText("svc-25");
  await user.click(checkbox("svc-25"));
  // The keyboard checks a row too.
  checkbox("svc-23").focus();
  await user.keyboard(" ");
  await user.click(checkbox("svc-24"));
  const bar = screen.getByRole("group", { name: batch.aria });
  within(bar).getByText(tt("deployments:batch.selected", { count: 3 }));

  await user.click(within(bar).getByRole("button", { name: batch.stop.button }));
  await screen.findByRole("dialog", { name: tt("deployments:batch.stop.confirm", { count: 3 }) });
  // Escape leaves without stopping anything; the selection stays.
  await user.keyboard("{Escape}");
  await waitFor(() => assert.ok(screen.queryByRole("dialog") === null, "the confirmation closed"));
  assert.equal(sent.length, 0);

  answers["POST /api/v1/deployments/23/stop"] = gone;
  answers["POST /api/v1/deployments/24/stop"] = deleting;
  answers["POST /api/v1/deployments/25/stop"] = { status: 200, body: { status: "stopping" } };
  await user.click(within(bar).getByRole("button", { name: batch.stop.button }));
  const dialog = await screen.findByRole("dialog", { name: tt("deployments:batch.stop.confirm", { count: 3 }) });
  within(dialog).getByText(batch.stop.body);
  await user.click(within(dialog).getByRole("button", { name: tt("deployments:batch.stop.action", { count: 3 }) }));

  const results = await screen.findByRole("dialog", { name: batch.stop.result });
  // One order per deployment, the drawer's own, in id order.
  assert.deepEqual(sent, [23, 24, 25].map((id) => ({ method: "POST", path: `/api/v1/deployments/${id}/stop` })));
  within(results).getByText(tt("deployments:batch.summary", { done: 1, notFound: 1, failed: 1 }));
  const failed = within(results).getByRole("list", { name: batch.failedList });
  assert.equal(within(failed).getAllByRole("listitem").length, 1, "a deployment already gone is not a failure");
  within(failed).getByText("svc-24");
  within(failed).getByText(tt("common:apiError.DEPLOYMENT_DELETING"));
  // The selection went with the orders.
  assert.ok(screen.queryByRole("group", { name: batch.aria }) === null, "the selection is cleared");
  await user.keyboard("{Escape}");
  await waitFor(() => assert.ok(screen.queryByRole("dialog") === null, "the results closed"));
});

test("a restart sends the strategy chosen, and a batch that all went through only says so", async () => {
  renderPage();
  const user = userEvent.setup();
  const bar = await select(user, ["svc-25", "svc-24"]);
  await user.click(within(bar).getByRole("button", { name: batch.restart.button }));
  const dialog = await screen.findByRole("dialog", { name: tt("deployments:batch.restart.confirm", { count: 2 }) });
  // Rolling is the default, as for one deployment.
  within(dialog).getByText(tt("deployments:detail.restart.rollingDescription"));
  await user.click(within(dialog).getByRole("radio", { name: tt("deployments:detail.restart.strategyAll") }));
  within(dialog).getByText(tt("deployments:detail.restart.confirmDescription"));
  await user.click(within(dialog).getByRole("button", { name: tt("deployments:batch.restart.action", { count: 2 }) }));

  await screen.findByText(tt("deployments:batch.summary", { done: 2, notFound: 0, failed: 0 }));
  assert.deepEqual(sent, [24, 25].map((id) => ({ method: "POST", path: `/api/v1/deployments/${id}/restart`, body: { strategy: "all" } })));
  assert.ok(screen.queryByRole("dialog", { name: batch.restart.result }) === null, "nothing failed, so no results to read");
});

test("a refusal carries its params into the reason, as for one deployment", async () => {
  renderPage();
  const user = userEvent.setup();
  const bar = await select(user, ["svc-25"]);
  answers["POST /api/v1/deployments/25/restart"] = { status: 409, body: { error: "only an active deployment can be restarted", code: "DEPLOYMENT_NOT_ACTIVE", params: { state: "stopped" } } };
  await user.click(within(bar).getByRole("button", { name: batch.restart.button }));
  const dialog = await screen.findByRole("dialog", { name: tt("deployments:batch.restart.confirm", { count: 1 }) });
  await user.click(within(dialog).getByRole("button", { name: tt("deployments:batch.restart.action", { count: 1 }) }));
  const results = await screen.findByRole("dialog", { name: batch.restart.result });
  within(results).getByText(tt("common:apiError.DEPLOYMENT_NOT_ACTIVE", { state: "stopped" }));
  assert.deepEqual(sent[0].body, { strategy: "rolling" });
});

test("start and delete send the drawer's orders, and a forced delete says so on its button", async () => {
  renderPage();
  const user = userEvent.setup();
  let bar = await select(user, ["svc-25"]);
  await user.click(within(bar).getByRole("button", { name: batch.start.button }));
  let dialog = await screen.findByRole("dialog", { name: tt("deployments:batch.start.confirm", { count: 1 }) });
  await user.click(within(dialog).getByRole("button", { name: tt("deployments:batch.start.action", { count: 1 }) }));
  await screen.findByText(tt("deployments:batch.summary", { done: 1, notFound: 0, failed: 0 }));
  assert.deepEqual(sent, [{ method: "POST", path: "/api/v1/deployments/25/start" }]);

  sent = [];
  answers["DELETE /api/v1/deployments/24?force=true"] = { status: 200, body: { status: "deleted" } };
  answers["DELETE /api/v1/deployments/25?force=true"] = { status: 200, body: { status: "deleted" } };
  bar = await select(user, ["svc-25", "svc-24"]);
  await user.click(within(bar).getByRole("button", { name: batch.delete.button }));
  dialog = await screen.findByRole("dialog", { name: tt("deployments:batch.delete.confirm", { count: 2 }) });
  within(dialog).getByText(tt("deployments:delete.description"));
  await user.click(within(dialog).getByRole("checkbox", { name: tt("deployments:delete.force") }));
  within(dialog).getByText(tt("deployments:delete.forceWarning"));
  await user.click(within(dialog).getByRole("button", { name: tt("deployments:batch.delete.forceAction", { count: 2 }) }));
  await waitFor(() => assert.ok(screen.queryByRole("dialog") === null, "the confirmation closed"));
  assert.deepEqual(sent, [24, 25].map((id) => ({ method: "DELETE", path: `/api/v1/deployments/${id}?force=true` })));
});

test("while the orders are under way the confirmation cannot be sent again or left", async () => {
  renderPage();
  const user = userEvent.setup();
  const bar = await select(user, ["svc-25", "svc-24"]);
  let answer = () => {};
  hold = new Promise((resolve) => { answer = resolve; });
  await user.click(within(bar).getByRole("button", { name: batch.stop.button }));
  const dialog = await screen.findByRole("dialog", { name: tt("deployments:batch.stop.confirm", { count: 2 }) });
  const confirm = within(dialog).getByRole("button", { name: tt("deployments:batch.stop.action", { count: 2 }) });
  await user.click(confirm);
  await waitFor(() => assert.equal(sent.length, 1));
  within(dialog).getByText(tt("deployments:batch.progress", { done: 0, total: 2 }));
  assert.ok((confirm as HTMLButtonElement).disabled, "the pending confirmation is disabled");
  assert.ok((within(dialog).getByRole("button", { name: tt("deployments:delete.cancel") }) as HTMLButtonElement).disabled, "and so is leaving it");
  await user.keyboard("{Escape}");
  assert.ok(screen.getByRole("dialog", { name: tt("deployments:batch.stop.confirm", { count: 2 }) }), "Escape does not leave it either");
  await act(async () => { confirm.click(); });
  assert.equal(sent.length, 1, "a second click sends nothing");
  await act(async () => { answer(); });
  await waitFor(() => assert.ok(screen.queryByRole("dialog") === null, "the confirmation closed"));
  assert.equal(sent.length, 2);
});

test("another page clears the selection", async () => {
  renderPage();
  const user = userEvent.setup();
  await select(user, ["svc-25"]);
  await user.click(screen.getByRole("button", { name: tt("common:resourceTable.nextPage") }));
  await screen.findByText("svc-5");
  assert.ok(screen.queryByRole("group", { name: batch.aria }) === null, "the selection is cleared");
});
