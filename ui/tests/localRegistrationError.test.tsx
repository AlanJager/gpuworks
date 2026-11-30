import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import { createI18n } from "./helpers/dom.ts";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { installFleet } from "./helpers/fakeFleet.ts";
import { list } from "./helpers/listPage.ts";
const { cleanup, render, screen, fireEvent, waitFor } = await import("@testing-library/react");
const { message } = await import("antd");
const { APIError } = await import("../src/apiError.ts");
const { localRegistrationErrorText, storageImportErrorText } = await import("../src/pages/models/localRegistrationError.ts");
const { RegisterModal } = await import("../src/pages/models/RegisterModelModal.tsx");
const { api } = await import("../src/api.ts");
const original = { nodes: api.nodes, nodesPage: api.nodesPage, storages: api.storages, imageVersions: api.imageVersions, previewLocalModel: api.previewLocalModel, registerLocalModel: api.registerLocalModel };
const originalError = message.error;
afterEach(() => { cleanup(); Object.assign(api, original); message.error = originalError; });

// The server's refusal of a node directory: the code, and every finding by
// check id (internal/server/api/model_dir_admission.go).
const findings = [
  { check: "unverified_component", status: "warn", path: "模型/text_encoder", detail: "no local validation contract is available for component class transformers.Qwen3VLForConditionalGeneration" },
  { check: "declared_file_missing", status: "fail", path: "模型/model-00002-of-00002.safetensors" },
];
const refusal = () => new APIError("MODEL_DIRECTORY_REJECTED", { findings }, "the directory cannot be registered as a model:\n...", 400);

for (const lng of ["zh", "en"] as const) {
  test(`${lng} renders each finding by its check id and keeps paths and the node's detail verbatim`, async () => {
    const { i18n, locale } = await createI18n(["models", "storage"], lng);
    const t = i18n.getFixedT(lng, "models");
    const rendered = localRegistrationErrorText(t, refusal());
    const lines = rendered.split("\n");
    assert.equal(lines[0], locale.common.apiError.MODEL_DIRECTORY_REJECTED);
    assert.equal(lines[1], `- 模型/text_encoder: ${locale.storage.scan.metadataIssue.unverified_component} (${findings[0].detail})`);
    assert.equal(lines[2], `- 模型/model-00002-of-00002.safetensors: ${locale.models.register.finding.declared_file_missing} [${locale.models.register.findingBlocking}]`);
    const detail = { code: "MODEL_DIRECTORY_REJECTED", params: { findings }, message: "fallback" };
    assert.equal(storageImportErrorText(t, detail, "fallback"), rendered, "a storage import's refusal reads the same");
  });

  test(`${lng} shows the refusal for both preview and registration`, async () => {
    const { i18n, locale } = await createI18n(["models", "storage"], lng);
    const text = locale.models;
    installFleet(api as never, [{ uuid: "n1", hostname: "diagnostic-node", gpu_count: 0, state: "online" }] as never);
    api.storages = (async () => list([])) as never;
    api.imageVersions = (async () => list([])) as never;
    api.previewLocalModel = (async (_node: string, path: string) => {
      if (path === "/models/broken") throw refusal();
      return { node_uuid: "n1", path, source_id: "local/fixed", name: "fixed", weight_bytes: 1024 };
    }) as never;
    api.registerLocalModel = (async () => { throw refusal(); }) as never;
    const messages: string[] = [];
    message.error = ((value: unknown) => { messages.push(String(value)); }) as never;
    render(<I18nextProvider i18n={i18n}><RegisterModal open onClose={() => {}} onDone={() => {}} /></I18nextProvider>);
    fireEvent.mouseDown(screen.getByRole("combobox", { name: text.column.source }));
    fireEvent.click(await screen.findByText(text.register.localPath));
    fireEvent.mouseDown(await screen.findByRole("combobox", { name: text.detail.node }));
    fireEvent.click(await screen.findByText("diagnostic-node"));
    const path = screen.getByPlaceholderText("/models/Qwen/Qwen3-8B");
    fireEvent.change(path, { target: { value: "/models/broken" } });
    fireEvent.click(screen.getByRole("button", { name: text.register.parsePreview }));
    await waitFor(() => assert.equal(messages.length, 1));
    assert.ok(messages[0].includes(text.register.finding.declared_file_missing), messages[0]);
    assert.ok(screen.queryByRole("button", { name: text.register.confirm }) === null, "a refused preview offers no confirmation");
    fireEvent.change(path, { target: { value: "/models/fixed" } });
    fireEvent.click(screen.getByRole("button", { name: text.register.parsePreview }));
    fireEvent.click(await screen.findByRole("button", { name: text.register.confirm }));
    await waitFor(() => assert.equal(messages.length, 2));
    assert.ok(messages[1].includes(text.register.finding.declared_file_missing), messages[1]);
  });
}

test("errors that are not the directory check's keep their own text", async () => {
  const { i18n } = await createI18n(["models"], "zh");
  const t = i18n.getFixedT("zh", "models");
  assert.equal(localRegistrationErrorText(t, new Error("node offline")), "node offline");
  assert.equal(localRegistrationErrorText(t, new APIError("SOME_OTHER_ERROR", {}, "other failure", 400)), "other failure");
  assert.equal(storageImportErrorText(t, undefined, "invalid relative path"), "invalid relative path");
});
