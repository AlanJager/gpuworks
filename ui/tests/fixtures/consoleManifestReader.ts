import assert from "node:assert/strict";
import { test } from "node:test";
import "../helpers/dom.ts";

// Like appShell's signed-in console, with the real polling and cross-tab channel.
test("manifest loaded", async () => {
  const { consoleManifestApi } = await import("../../src/consoleManifest.ts");
  const { loadConsoleManifest } = await import("../../src/extensions/featureAccess.ts");
  consoleManifestApi.manifest = async () => ({ edition: "community", features: [], nav: [], banners: [], actions: [] });
  assert.equal(await loadConsoleManifest(), true);
});
