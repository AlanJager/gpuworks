import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { afterEach, mock, test } from "node:test";
import { promisify } from "node:util";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n } from "./helpers/dom.ts";

const { i18n, locale } = await createI18n([]);
const { cleanup, render, screen, waitFor } = await import("@testing-library/react");
const { MemoryRouter } = await import("react-router-dom");
const manifestModule = await import("../src/consoleManifest.ts");
const { default: PlatformNotice } = await import("../src/app/PlatformNotice.tsx");
const { resetConsoleManifestForTest, MANIFEST_CHANNEL, MANIFEST_REFRESH_MS } = await import("../src/extensions/featureAccess.ts");
const { refreshConsoleManifest } = await import("../src/extensions/sdk.ts");
type ConsolePlatform = import("../src/consoleManifest.ts").ConsolePlatform;

const c = locale.common as Record<string, any>;
const original = manifestModule.consoleManifestApi.manifest;
const peers: BroadcastChannel[] = [];
afterEach(() => {
  cleanup();
  manifestModule.consoleManifestApi.manifest = original;
  resetConsoleManifestForTest();
  for (const peer of peers.splice(0)) peer.close();
  setVisibility("visible");
  mock.timers.reset();
});

const locked: ConsolePlatform = { access: "locked", message: { code: "PLATFORM_LOCKED", message: "locked" } };

// serve answers the manifest request with the server's current limit and counts the reads.
function serve(initial?: ConsolePlatform) {
  const server = { platform: initial, reads: 0 };
  manifestModule.consoleManifestApi.manifest = async () => {
    server.reads++;
    return { edition: "test", features: [], nav: [], banners: [], platform: server.platform };
  };
  return server;
}

function setVisibility(state: "visible" | "hidden") {
  Object.defineProperty(document, "visibilityState", { value: state, configurable: true });
}

// anotherTab is a page of the same browser listening to and talking on the manifest channel.
function anotherTab() {
  const peer = new BroadcastChannel(MANIFEST_CHANNEL);
  peers.push(peer);
  const heard: unknown[] = [];
  peer.onmessage = (event: MessageEvent) => { heard.push(event.data); };
  return { peer, heard };
}

function renderNotice() {
  render(
    <I18nextProvider i18n={i18n}>
      <MemoryRouter initialEntries={["/nodes"]}><PlatformNotice /></MemoryRouter>
    </I18nextProvider>,
  );
}

// noticeShown says whether the notice is on the page. A failed assertion on the
// element itself would print a jsdom node, whose inspection blocks the event
// loop for minutes, so the tests compare this boolean.
const noticeShown = () => screen.queryByRole("alert") !== null;

const settle = () => new Promise((resolve) => setTimeout(resolve, 50));

// eventually polls check on the real setTimeout until it passes (at most 5 s). The
// tests that mock setInterval cannot use waitFor or findBy*: Testing Library polls
// with setInterval, which the mock holds back.
async function eventually(check: () => void) {
  const deadline = Date.now() + 5_000;
  for (;;) {
    try { check(); return; } catch (error) { if (Date.now() > deadline) throw error; }
    await settle();
  }
}

test("a refresh in another tab of the browser reaches an open page without a reload", async () => {
  const server = serve(locked);
  renderNotice();
  assert.ok((await screen.findByRole("alert")).textContent?.includes(c.apiError.PLATFORM_LOCKED));

  // The other tab lifted the limit (a trial started there) and refreshed.
  server.platform = undefined;
  anotherTab().peer.postMessage("changed");
  await waitFor(() => assert.equal(noticeShown(), false, "the notice went"));
  assert.equal(server.reads, 2);
});

test("a refresh on this page tells the other tabs once its answer shows, and a failed one tells nobody", async () => {
  const server = serve(locked);
  renderNotice();
  await screen.findByRole("alert");
  const other = anotherTab();

  manifestModule.consoleManifestApi.manifest = async () => { throw new Error("offline"); };
  assert.equal(await refreshConsoleManifest(), false);
  await settle();
  assert.deepEqual(other.heard, [], "a failed refresh changed nothing the other tabs show");

  serve(undefined);
  assert.equal(await refreshConsoleManifest(), true);
  await waitFor(() => assert.deepEqual(other.heard, ["changed"]));
  assert.equal(noticeShown(), false, "the notice went");
  assert.equal(server.reads, 1, "the first server's one read, before the page changed it");
});

test("a visible page reads the manifest every refresh period and when it shows again; a hidden page reads nothing", async () => {
  mock.timers.enable({ apis: ["setInterval"] });
  const server = serve(locked);
  renderNotice();
  await eventually(() => assert.ok(screen.getByRole("alert").textContent?.includes(c.apiError.PLATFORM_LOCKED)));
  assert.equal(server.reads, 1);

  // A limit ending with time reaches a visible page within one period.
  server.platform = undefined;
  mock.timers.tick(MANIFEST_REFRESH_MS);
  await eventually(() => assert.equal(noticeShown(), false, "the notice went"));
  assert.equal(server.reads, 2);

  // Hidden: no polling, and a word from another tab waits for the page to show.
  setVisibility("hidden");
  server.platform = locked;
  mock.timers.tick(MANIFEST_REFRESH_MS * 3);
  anotherTab().peer.postMessage("changed");
  await settle();
  await settle();
  assert.equal(server.reads, 2, "a hidden page does not read the manifest");
  assert.equal(noticeShown(), false, "the hidden page kept what it showed");

  // Shown again: one read, and the page follows the server.
  setVisibility("visible");
  document.dispatchEvent(new window.Event("visibilitychange"));
  await eventually(() => assert.ok(screen.getByRole("alert").textContent?.includes(c.apiError.PLATFORM_LOCKED)));
  assert.equal(server.reads, 3);
});

test("a console that has not read the manifest watches nothing", async () => {
  mock.timers.enable({ apis: ["setInterval"] });
  const server = serve(locked);
  mock.timers.tick(MANIFEST_REFRESH_MS * 2);
  anotherTab().peer.postMessage("changed");
  document.dispatchEvent(new window.Event("visibilitychange"));
  await settle();
  assert.equal(server.reads, 0);
});

for (const setup of ["shared", "standalone"]) {
  test(`a manifest reader with a ${setup} DOM exits without --test-force-exit`, async () => {
    // Run the reader directly so the suite's forced exit cannot hide a live timer or channel.
    const env = { ...process.env };
    delete env.NODE_TEST_CONTEXT;
    const { stdout } = await promisify(execFile)(process.execPath, [
      "--import", "tsx", "./tests/fixtures/consoleManifestReader.ts", setup,
    ], { cwd: new URL("../", import.meta.url), env, timeout: 30_000 });
    assert.match(stdout, /manifest loaded/);
  });
}
