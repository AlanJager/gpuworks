import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import { readFileSync } from "node:fs";
import { JSDOM } from "jsdom";
import React from "react";
import { createInstance } from "i18next";
import { I18nextProvider, initReactI18next } from "react-i18next";

const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "http://localhost/" });
for (const name of [
  "window", "document", "navigator", "HTMLElement", "HTMLBodyElement", "SVGElement", "Element", "Node",
  "MutationObserver", "ShadowRoot", "getComputedStyle", "matchMedia", "requestAnimationFrame",
] as const) {
  if (dom.window[name] === undefined) continue;
  Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}
Object.defineProperty(dom.window, "matchMedia", {
  configurable: true,
  value: () => ({ matches: false, addListener() {}, removeListener() {}, addEventListener() {}, removeEventListener() {}, dispatchEvent: () => false }),
});
class ResizeObserverStub {
  observe() {}
  unobserve() {}
  disconnect() {}
}
Object.defineProperty(globalThis, "ResizeObserver", { value: ResizeObserverStub, configurable: true });

const load = (ns: string) => JSON.parse(readFileSync(new URL(`../src/i18n/locales/en/${ns}.json`, import.meta.url), "utf8"));
const common = load("common");
const nodes = load("nodes");

const i18n = createInstance();
await i18n.use(initReactI18next).init({
  lng: "en",
  fallbackLng: "en",
  defaultNS: "common",
  resources: { en: { common, nodes } },
  interpolation: { escapeValue: false },
});

const { cleanup, fireEvent, render, screen, waitFor } = await import("@testing-library/react");
const { NodeServerDialAddress, NodeServerURL } = await import("../src/components/NodeConnectionAddresses");
const apiModule = await import("../src/api");
const { FeedbackHost, message } = await import("../src/ui-kit/feedback");
const api = apiModule.api as Record<string, unknown>;
const required = { normalizer: (text: string) => text.replace(/\s*\*$/, "").trim() };
const edit = nodes.serverDialAddressEdit;
const urlEdit = nodes.serverURLEdit;

const restores: Array<() => void> = [];
function stub(name: string, impl: (...args: any[]) => unknown) {
  const original = api[name];
  const calls: any[][] = [];
  api[name] = async (...args: any[]) => {
    calls.push(args);
    return impl(...args);
  };
  restores.push(() => { api[name] = original; });
  return calls;
}
afterEach(() => {
  message.destroy();
  cleanup();
  while (restores.length) restores.pop()!();
});

function wrap(node: React.ReactElement) {
  return render(<I18nextProvider i18n={i18n}><FeedbackHost />{node}</I18nextProvider>);
}
const dialogClosed = () => {
  const dialog = screen.queryByRole("dialog");
  return !dialog || dialog.hasAttribute("data-closed") || dialog.hasAttribute("data-ending-style");
};

const dialed = {
  uuid: "n1",
  connect_mode: "server_dial",
  server_dial_address: "10.0.0.5:18800",
  server_dial_listen: "0.0.0.0:18800",
  server_dial_address_editable: true,
} as never;

test("a node the agent dials shows its address without an editor", () => {
  wrap(<NodeServerDialAddress node={{ uuid: "n2", connect_mode: "agent_dial" } as never} onUpdated={() => {}} />);
  assert.ok(screen.getByText("—"));
  assert.equal(screen.queryByRole("button", { name: edit.edit }), null);
});

test("editing saves the trimmed address, hands back the node and reports the new address", async () => {
  const saved = { ...(dialed as object), server_dial_address: "10.0.0.6:18800" };
  const puts = stub("putNodeServerDialAddress", () => saved);
  const updates: unknown[] = [];
  wrap(<NodeServerDialAddress node={dialed} onUpdated={(n) => updates.push(n)} />);
  assert.ok(screen.getByText("10.0.0.5:18800"));
  fireEvent.click(screen.getByRole("button", { name: edit.edit }));
  const input = await screen.findByLabelText(edit.label, required) as HTMLInputElement;
  assert.equal(input.value, "10.0.0.5:18800");
  assert.ok(screen.getByText(edit.hint.replace("{{port}}", "18800")));
  fireEvent.change(input, { target: { value: "  10.0.0.6 " } });
  fireEvent.click(screen.getByRole("button", { name: edit.save }));
  await waitFor(() => assert.equal(puts.length, 1));
  assert.deepEqual(puts[0], ["n1", "10.0.0.6"]);
  await waitFor(() => assert.deepEqual(updates, [saved]));
  await waitFor(() => assert.ok(screen.getByText(edit.saved.replace("{{address}}", "10.0.0.6:18800"))));
  await waitFor(() => assert.ok(dialogClosed()));
});

test("an empty address is refused before any request", async () => {
  const puts = stub("putNodeServerDialAddress", () => dialed);
  wrap(<NodeServerDialAddress node={dialed} onUpdated={() => {}} />);
  fireEvent.click(screen.getByRole("button", { name: edit.edit }));
  const input = await screen.findByLabelText(edit.label, required);
  fireEvent.change(input, { target: { value: "   " } });
  fireEvent.click(screen.getByRole("button", { name: edit.save }));
  await waitFor(() => assert.ok(screen.getByText(edit.required)));
  assert.equal(puts.length, 0);
});

test("a refused save keeps the dialog open with the server's reason", async () => {
  stub("putNodeServerDialAddress", () => { throw new Error("The compute node address “10.0.0.6:99999” is invalid."); });
  const updates: unknown[] = [];
  wrap(<NodeServerDialAddress node={dialed} onUpdated={(n) => updates.push(n)} />);
  fireEvent.click(screen.getByRole("button", { name: edit.edit }));
  const input = await screen.findByLabelText(edit.label, required);
  fireEvent.change(input, { target: { value: "10.0.0.6:99999" } });
  fireEvent.submit(input.closest("form")!);
  await waitFor(() => assert.ok(screen.getByText(edit.saveFailed.replace("{{detail}}", "The compute node address “10.0.0.6:99999” is invalid."))));
  assert.equal(updates.length, 0);
  assert.ok(!dialogClosed());
});

test("without a known listen port the hint names none", async () => {
  wrap(<NodeServerDialAddress node={{ uuid: "n3", connect_mode: "server_dial", server_dial_address_editable: true } as never} onUpdated={() => {}} />);
  fireEvent.click(screen.getByRole("button", { name: edit.edit }));
  await screen.findByLabelText(edit.label, required);
  assert.ok(screen.getByText(edit.hintNoPort));
});

const dialing = {
  uuid: "n4",
  connect_mode: "agent_dial",
  server_url: "http://10.0.0.9:8800",
  server_url_editable: true,
} as never;

test("a node without a recorded server address offers no editor and no adoption", () => {
  wrap(<NodeServerURL node={{ uuid: "n5", connect_mode: "agent_dial" } as never} onUpdated={() => {}} />);
  assert.equal(screen.queryByRole("button", { name: urlEdit.edit }), null);
  assert.equal(screen.queryByRole("button", { name: urlEdit.adopt }), null);
});

test("editing the server address saves the trimmed value", async () => {
  const saved = { ...(dialing as object), server_url: "https://gw.example.com" };
  const puts = stub("putNodeServerURL", () => saved);
  const updates: unknown[] = [];
  wrap(<NodeServerURL node={dialing} onUpdated={(n) => updates.push(n)} />);
  assert.equal(screen.queryByRole("button", { name: urlEdit.adopt }), null);
  fireEvent.click(screen.getByRole("button", { name: urlEdit.edit }));
  const input = await screen.findByLabelText(urlEdit.label, required) as HTMLInputElement;
  assert.equal(input.value, "http://10.0.0.9:8800");
  assert.ok(screen.getByText(urlEdit.hint));
  fireEvent.change(input, { target: { value: " https://gw.example.com " } });
  fireEvent.click(screen.getByRole("button", { name: urlEdit.save }));
  await waitFor(() => assert.equal(puts.length, 1));
  assert.deepEqual(puts[0], ["n4", "https://gw.example.com"]);
  await waitFor(() => assert.deepEqual(updates, [saved]));
  await waitFor(() => assert.ok(screen.getByText(urlEdit.saved.replace("{{address}}", "https://gw.example.com"))));
});

test("the address the agent dials is adopted only after confirming", async () => {
  const reported = { ...(dialing as object), agent_server_url: "http://172.18.30.154:8800" } as never;
  const saved = { ...(dialing as object), server_url: "http://172.18.30.154:8800" };
  const puts = stub("putNodeServerURL", () => saved);
  const updates: unknown[] = [];
  wrap(<NodeServerURL node={reported} onUpdated={(n) => updates.push(n)} />);
  assert.ok(screen.getByText(urlEdit.agentDials.replace("{{address}}", "http://172.18.30.154:8800")));
  fireEvent.click(screen.getByRole("button", { name: urlEdit.adopt }));
  await screen.findByText(urlEdit.adoptConfirm.replace("{{address}}", "http://172.18.30.154:8800"));
  assert.equal(puts.length, 0);
  const confirm = screen.getAllByRole("button", { name: urlEdit.adopt }).at(-1)!;
  fireEvent.click(confirm);
  await waitFor(() => assert.equal(puts.length, 1));
  assert.deepEqual(puts[0], ["n4", "http://172.18.30.154:8800"]);
  await waitFor(() => assert.deepEqual(updates, [saved]));
});

test("a refused server address keeps the dialog open with the reason", async () => {
  stub("putNodeServerURL", () => { throw new Error("The node address gw:8800 is invalid."); });
  wrap(<NodeServerURL node={dialing} onUpdated={() => {}} />);
  fireEvent.click(screen.getByRole("button", { name: urlEdit.edit }));
  const input = await screen.findByLabelText(urlEdit.label, required);
  fireEvent.change(input, { target: { value: "gw:8800" } });
  fireEvent.submit(input.closest("form")!);
  await waitFor(() => assert.ok(screen.getByText(urlEdit.saveFailed.replace("{{detail}}", "The node address gw:8800 is invalid."))));
  assert.ok(!dialogClosed());
});
