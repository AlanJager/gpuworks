import assert from "node:assert/strict";
import { after, test } from "node:test";

if (process.argv[2] === "standalone") {
  // deployAcquisition installs its own document and tracks message channels.
  const { JSDOM } = await import("jsdom");
  const { trackMessageChannels } = await import("../helpers/trackedMessageChannels.ts");
  const closeChannels = trackMessageChannels();
  const dom = new JSDOM("", { url: "http://localhost/" });
  Object.defineProperty(globalThis, "window", { value: dom.window, configurable: true });
  Object.defineProperty(globalThis, "document", { value: dom.window.document, configurable: true });
  after(() => { closeChannels(); dom.window.close(); });
} else {
  await import("../helpers/dom.ts");
}

// Like appShell's signed-in console, with the real polling and cross-tab channel.
test("manifest loaded", async () => {
  const { consoleManifestApi } = await import("../../src/consoleManifest.ts");
  const { loadConsoleManifest } = await import("../../src/extensions/featureAccess.ts");
  consoleManifestApi.manifest = async () => ({ edition: "community", features: [], nav: [], banners: [], actions: [] });
  assert.equal(await loadConsoleManifest(), true);
});
