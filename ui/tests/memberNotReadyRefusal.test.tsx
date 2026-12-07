import assert from "node:assert/strict";
import { after, afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n, dom } from "./helpers/dom.ts";
import { trackMessageChannels } from "./helpers/trackedMessageChannels.ts";

// A page that polls the API, answered by a control-plane member whose
// business is closed (ADR 0109 decision 15): the 503 carries
// CLUSTER_MEMBER_NOT_READY, and the page shows that refusal in the reader's
// language, never the server's English fallback; once the member serves
// again, asking again shows the data.

const closeChannels = trackMessageChannels();
const { cleanup, render, screen, waitFor } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { default: DeploymentImageProgress } = await import("../src/pages/DeploymentImageProgress.tsx");

const fallback = "member business service is not ready";
// The closed member's answer, byte for byte as the server writes it.
const closedMember = () => new Response(`{"code":"CLUSTER_MEMBER_NOT_READY","error":"${fallback}"}\n`, {
  status: 503,
  headers: { "Content-Type": "application/json", "X-Content-Type-Options": "nosniff", "Cache-Control": "no-store", "Retry-After": "2", "X-Gpuworks-Refusal": "no_known_leader" },
});

const originalFetch = globalThis.fetch;
afterEach(() => { cleanup(); globalThis.fetch = originalFetch; });
after(() => { closeChannels(); dom.window.close(); });

for (const lng of ["en", "zh"] as const) {
  test(`${lng}: a polled panel shows a closed member's refusal in the reader's language and recovers on request`, async () => {
    const { i18n, locale } = await createI18n(["deployments"], lng);
    let open = false;
    const asked: string[] = [];
    globalThis.fetch = (async (input: RequestInfo | URL) => {
      const path = String(input);
      asked.push(path);
      if (!open) return closedMember();
      if (path.startsWith("/api/v1/images/versions")) return Response.json({ items: [{ id: 23, series_id: 4, image_ref: "registry/runner:v1" }] });
      if (path === "/api/v1/images/4") return Response.json({ id: 4, versions: [{ id: 23, nodes: [{ node_uuid: "u-1", node_name: "gpu-target", state: "present", size_bytes: 1024 }] }] });
      return new Response("", { status: 404 });
    }) as typeof fetch;
    render(<I18nextProvider i18n={i18n}><DeploymentImageProgress imageRef="registry/runner:v1" node="gpu-target" /></I18nextProvider>);

    const refusal = locale.common.apiError.CLUSTER_MEMBER_NOT_READY;
    assert.ok(refusal && refusal !== fallback);
    assert.ok(await screen.findByText(refusal));
    assert.ok(screen.getByText(locale.deployments.imagePreparation.unavailable));
    assert.equal(screen.queryByText(new RegExp(fallback)), null, "the English fallback is not shown");
    assert.equal(screen.queryByText(/CLUSTER_MEMBER_NOT_READY/), null, "nor the bare code");
    assert.ok(asked.length >= 1 && asked.every((path) => path.startsWith("/api/v1/images/versions")));

    // The member serves again; the reader asks again from the keyboard.
    open = true;
    const user = userEvent.setup({ document: dom.window.document });
    screen.getByRole("button", { name: locale.deployments.imagePreparation.reload }).focus();
    await user.keyboard("{Enter}");
    assert.ok(await screen.findByText(locale.deployments.imagePreparation.present));
    await waitFor(() => assert.equal(screen.queryByText(refusal), null));
  });
}
