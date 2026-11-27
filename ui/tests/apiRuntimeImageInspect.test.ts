import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import { JSDOM } from "jsdom";

const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "http://localhost/" });
for (const name of ["window", "document", "navigator"] as const) {
  Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}
const { api } = await import("../src/api.ts");
const originalFetch = globalThis.fetch;
afterEach(() => { globalThis.fetch = originalFetch; });

// The node is named by the path; the body is the image on it, in the keys
// the server's request takes, so the strict decoder accepts it.
test("inspecting a node's runtime image names the node in the path, not the body", async () => {
  const requests: { url: string; method?: string; body: unknown }[] = [];
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    requests.push({ url: String(input), method: init?.method, body: JSON.parse(String(init?.body)) });
    return Response.json({ metadata: {} });
  }) as typeof fetch;
  await api.inspectRuntimeImage({
    node_uuid: "node/1", ref: "repo/vllm:1", identity: "sha256:abc",
    namespace: "k8s.io", target_namespace: "gpuworks", runtime: "nerdctl",
  });
  assert.deepEqual(requests, [{
    url: "/api/v1/images/nodes/node%2F1/runtime-images/inspect",
    method: "POST",
    body: { ref: "repo/vllm:1", identity: "sha256:abc", namespace: "k8s.io", target_namespace: "gpuworks", runtime: "nerdctl" },
  }]);
});
