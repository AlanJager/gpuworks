import assert from "node:assert/strict";
import fs from "node:fs";
import { afterEach, test } from "node:test";
import { JSDOM } from "jsdom";
import React from "react";
import { createInstance } from "i18next";
import { I18nextProvider, initReactI18next } from "react-i18next";

const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "http://localhost/" });
for (const name of ["window", "document", "navigator", "HTMLElement", "SVGElement", "Element", "Node", "MutationObserver", "ShadowRoot"] as const) {
  Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}
Object.defineProperty(globalThis, "getComputedStyle", { value: (element: Element) => dom.window.getComputedStyle(element), configurable: true });
Object.defineProperty(dom.window, "matchMedia", { configurable: true, value: () => ({ matches: false, addListener() {}, removeListener() {}, addEventListener() {}, removeEventListener() {}, dispatchEvent: () => false }) });
class ResizeObserverStub { observe() {} unobserve() {} disconnect() {} }
Object.defineProperty(globalThis, "ResizeObserver", { value: ResizeObserverStub, configurable: true });

const settingsLocale = JSON.parse(fs.readFileSync(new URL("../src/i18n/locales/en/settings.json", import.meta.url), "utf8"));
const i18n = createInstance();
await i18n.use(initReactI18next).init({
  lng: "en",
  fallbackLng: "en",
  resources: { en: { settings: settingsLocale } },
  defaultNS: "settings",
  interpolation: { escapeValue: false },
});

const { MemoryRouter, Route, Routes } = await import("react-router-dom");
const { cleanup, render, screen, waitFor, within } = await import("@testing-library/react");
const userEventModule = await import("@testing-library/user-event");
const userEvent = userEventModule.default ?? userEventModule;
const apiModule = await import("../src/api.ts");
const { outboundPolicyApi } = await import("../src/outboundPolicyApi.ts");
const { defaultTerminalSettings } = await import("../src/terminal.ts");
const SettingsPage = (await import("../src/pages/SettingsPage.tsx")).default;

afterEach(() => cleanup());

// What GET /api/v1/settings lists for a setting the server cannot read
// (internal/server/api/settings_values.go): the marker in place of its value.
const unreadableTerminal = {
  error: {
    code: "SETTING_JSON_INVALID",
    params: { setting: "terminal" },
    message: "setting \"terminal\" is not valid JSON",
  },
};

function stubAPI(settings: Record<string, unknown>) {
  const puts: { key: string; value: unknown }[] = [];
  const original = {
    settings: apiModule.api.settings,
    putSetting: apiModule.api.putSetting,
    securitySettings: apiModule.api.securitySettings,
    mcpStatus: apiModule.api.mcpStatus,
    outbound: outboundPolicyApi.get,
  };
  apiModule.api.settings = async () => settings as never;
  apiModule.api.putSetting = async (key: string, value: unknown) => {
    puts.push({ key, value });
  };
  apiModule.api.securitySettings = async () => ({ playground_preview_network: false, inference_open_access: false }) as never;
  apiModule.api.mcpStatus = async () => ({ enabled: false, path: "/api/v1/mcp", protocol_version: "", tools: [] }) as never;
  outboundPolicyApi.get = async () => { throw new Error("not under test"); };
  return {
    puts,
    restore: () => {
      apiModule.api.settings = original.settings;
      apiModule.api.putSetting = original.putSetting;
      apiModule.api.securitySettings = original.securitySettings;
      apiModule.api.mcpStatus = original.mcpStatus;
      outboundPolicyApi.get = original.outbound;
    },
  };
}

function renderPage() {
  return render(
    <I18nextProvider i18n={i18n}>
      <MemoryRouter initialEntries={["/settings#access"]}>
        <Routes>
          <Route path="*" element={<SettingsPage />} />
        </Routes>
      </MemoryRouter>
    </I18nextProvider>,
  );
}

async function saveTerminalCard() {
  const title = await screen.findByText(settingsLocale.terminal.title as string);
  const card = title.closest("div.ant-card") as HTMLElement;
  await userEvent.click(within(card).getByRole("button", { name: settingsLocale.common.save as string }));
}

test("an unreadable terminal setting shows the defaults and saving writes them in its place", async () => {
  const stub = stubAPI({ terminal: unreadableTerminal, orphan_cleanup: false });
  try {
    renderPage();
    // Let the settings read settle before saving, so a merge of the marker
    // would already have happened.
    await waitFor(() => assert.ok(screen.getByText(settingsLocale.terminal.title as string)));
    await new Promise((resolve) => setTimeout(resolve, 0));
    await saveTerminalCard();
    await waitFor(() => assert.equal(stub.puts.length, 1));
    assert.equal(stub.puts[0].key, "terminal");
    // The body is the policy alone: an "error" key would be refused by the
    // server's strict decode, leaving the setting unrepairable from here.
    assert.deepEqual(stub.puts[0].value, defaultTerminalSettings);
  } finally {
    stub.restore();
  }
});

test("a readable terminal setting is shown and saved as stored", async () => {
  const stored = { enabled: false, idle_timeout_min: 30, grace_sec: 10, max_per_node: 2, max_global: 8 };
  const stub = stubAPI({ terminal: stored });
  try {
    renderPage();
    const title = await screen.findByText(settingsLocale.terminal.title as string);
    const card = title.closest("div.ant-card") as HTMLElement;
    await waitFor(() => assert.equal(within(card).getByRole("switch").getAttribute("aria-checked"), "false"));
    await saveTerminalCard();
    await waitFor(() => assert.equal(stub.puts.length, 1));
    assert.deepEqual(stub.puts[0].value, stored);
  } finally {
    stub.restore();
  }
});
