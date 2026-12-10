import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n } from "./helpers/dom.ts";
import type { ImageCatalogEntry } from "../src/api.ts";

const { cleanup, fireEvent, render, screen, within } = await import("@testing-library/react");
const ImageNodeTable = (await import("../src/pages/images/ImageNodeTable.tsx")).default;

afterEach(cleanup);

// A present row whose forced re-fetch failed keeps the image it had: the
// table shows it as present, with no source for the failed attempt, and the
// details say the re-fetch failed and why, as the server's code and message
// describe it.
for (const language of ["en", "zh"] as const) {
  test(`a failed forced re-fetch over a held image reads as a failure with its reason (${language})`, async () => {
    const { i18n, locale } = await createI18n(["images"], language);
    const expand = locale.common.resourceTable.expandRow;
    const version = {
      id: 9, series_id: 3, name: "runner", image_ref: "canonical.example/team/runner:v1",
      source: "custom", enabled: true, reference_count: 0, registry_sources: [],
      nodes: [
        { node_uuid: "n-refetch", node_name: "host-refetch", node_state: "online", state: "present",
          transfer_error_code: "IMAGE_REFETCH_FAILED", message: "load image archive: unexpected EOF", image_digest_id: "sha256:old" },
        { node_uuid: "n-ok", node_name: "host-ok", node_state: "online", state: "present", source: "url", message: "image archive loaded" },
      ],
    } as ImageCatalogEntry;
    render(React.createElement(I18nextProvider, { i18n }, React.createElement(ImageNodeTable, {
      selectedVersion: version, inspecting: null, availablePeer: () => false,
      modeFor: () => "direct", setMode: () => {}, pullVersion: () => {},
      probeImage: async () => {}, syncFromPeer: async () => {}, pullFromURL: async () => {},
      inspectVersion: () => {}, cancelTransfer: () => {}, removeFromNode: () => {},
      repullVersion: () => {},
    })));

    const failed = screen.getByRole("row", { name: /(^|\s)host-refetch / });
    assert.equal(within(failed).queryByText("URL", { exact: true }), null, "the failed attempt is not where the held image came from");
    fireEvent.click(within(failed).getByRole("button", { name: expand }));
    const want = language === "en"
      ? "The re-fetch failed; this node keeps the image it already had. Reason: load image archive: unexpected EOF"
      : "重新获取失败，该节点保留原有镜像。原因：load image archive: unexpected EOF";
    screen.getByText(want, { exact: true });

    const ok = screen.getByRole("row", { name: /(^|\s)host-ok / });
    fireEvent.click(within(ok).getByRole("button", { name: expand }));
    screen.getByText("image archive loaded", { exact: true });
  });
}

// Every ending of a peer image copy carries a code (GWKS-1016): a known one
// reads as its own copy without the server's English, and the fallback
// PEER_TRANSFER_FAILED keeps the original text as its reason.
for (const language of ["en", "zh"] as const) {
  test(`peer image copy endings read by code (${language})`, async () => {
    const { i18n, locale } = await createI18n(["images"], language);
    const expand = locale.common.resourceTable.expandRow;
    const unconfirmed = "image archive transferred, but target docker load did not confirm completion";
    const reset = "send peer image archive: target reset the connection";
    const version = {
      id: 9, series_id: 3, name: "runner", image_ref: "canonical.example/team/runner:v1",
      source: "custom", enabled: true, reference_count: 0, registry_sources: [],
      nodes: [
        { node_uuid: "n-unconfirmed", node_name: "host-unconfirmed", node_state: "online", state: "failed", source: "peer",
          transfer_error_code: "PEER_TARGET_UNCONFIRMED", message: unconfirmed },
        { node_uuid: "n-failed", node_name: "host-failed", node_state: "online", state: "failed", source: "peer",
          transfer_error_code: "PEER_TRANSFER_FAILED", message: reset },
      ],
    } as ImageCatalogEntry;
    render(React.createElement(I18nextProvider, { i18n }, React.createElement(ImageNodeTable, {
      selectedVersion: version, inspecting: null, availablePeer: () => false,
      modeFor: () => "direct", setMode: () => {}, pullVersion: () => {},
      probeImage: async () => {}, syncFromPeer: async () => {}, pullFromURL: async () => {},
      inspectVersion: () => {}, cancelTransfer: () => {}, removeFromNode: () => {},
      repullVersion: () => {},
    })));

    fireEvent.click(within(screen.getByRole("row", { name: /(^|\s)host-unconfirmed / })).getByRole("button", { name: expand }));
    const wantUnconfirmed = language === "en"
      ? "The source sent the copy, but this node did not report in time that it installed it. Retry from the selected source or choose a download."
      : "源节点已发出副本，但该节点没有及时上报已装好。可重试原来源或选择下载。";
    screen.getByText(wantUnconfirmed, { exact: true });
    assert.equal(screen.queryByText(unconfirmed, { exact: true }), null, "the server's English is only the fallback");

    fireEvent.click(within(screen.getByRole("row", { name: /(^|\s)host-failed / })).getByRole("button", { name: expand }));
    const wantFailed = language === "en"
      ? `The peer transfer failed. Reason: ${reset}`
      : `节点间传输失败。原因：${reset}`;
    screen.getByText(wantFailed, { exact: true });
  });
}
