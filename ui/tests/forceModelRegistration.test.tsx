import assert from "node:assert/strict";
import { afterEach, beforeEach, test } from "node:test";
import { createI18n } from "./helpers/dom.ts";
import React from "react";
import { installFleet } from "./helpers/fakeFleet.ts";
import { I18nextProvider } from "react-i18next";
import { list } from "./helpers/listPage.ts";

const { i18n, locale } = await createI18n(["models"]);
const models = locale.models;
const { cleanup, fireEvent, render, screen, waitFor } = await import("@testing-library/react");
const apiModule = await import("../src/api.ts");
const { RegisterPathModal } = await import("../src/pages/ModelsPageParts.tsx");
const { RegisterModal } = await import("../src/pages/models/RegisterModelModal.tsx");
const { default: RegisterStorageModelModal } = await import("../src/pages/storage/RegisterStorageModelModal.tsx");

const api = apiModule.api;
const original = { importStorage: api.importStorage, storages: api.storages, registerModelPath: api.registerModelPath, registerLocalModel: api.registerLocalModel, previewLocalModel: api.previewLocalModel, imageVersions: api.imageVersions, nodesPage: api.nodesPage, nodes: api.nodes };
// The dialogs search nodes on the server (NodePicker); the fake answers as GET /nodes?page=… does,
// and refuses a request for the whole fleet.
afterEach(() => { cleanup(); Object.assign(api, original) });

function storage(over: Record<string, unknown>) {
  return { id: 1, name: "default", type: "local", enabled: true, is_default: true, all_nodes: true, path: "/data", targets: [], nodes: { total: 1, ready: 1, problems: [] }, writable: true, model_count: 0, deployment_ids: [], ...over };
}
const oneLocal = [storage({}), storage({ id: 3, name: "archive", type: "nfs", is_default: false }), storage({ id: 2, name: "off", is_default: false, enabled: false })];
const nodes = [{ uuid: "n1", hostname: "gpu3", gpu_count: 8, state: "online" }] as never[];
const model = { id: 9, source: "modelscope", source_id: "Qwen/Qwen3-8B", name: "Qwen3-8B" } as never;

async function fillPath(path = "/models/qwen") {
  fireEvent.mouseDown(screen.getAllByRole("combobox").at(-1)!); // the node select has only a placeholder
  fireEvent.click(await screen.findByText(/gpu3/));
  fireEvent.change(screen.getByPlaceholderText("/models/Qwen/Qwen3-8B"), { target: { value: path } });
}
function renderPath() {
  return render(<I18nextProvider i18n={i18n}><RegisterPathModal model={model} onClose={() => {}} onDone={() => {}} /></I18nextProvider>);
}

beforeEach(() => { installFleet(api as never, nodes as never); });

async function registerLocal(storages: unknown[]) {
  api.storages = (async () => list(storages)) as never;
  api.imageVersions = (async () => list([])) as never;
  api.previewLocalModel = (async () => ({ node_uuid: "n1", path: "/models/qwen", source_id: "local/qwen", name: "qwen", weight_bytes: 1024, input_modalities: ["text"] })) as never;
  const bodies: unknown[] = [];
  api.registerLocalModel = (async (body: unknown) => { bodies.push(body); return {}; }) as never;
  render(<I18nextProvider i18n={i18n}><RegisterModal open onClose={() => {}} onDone={() => {}} /></I18nextProvider>);
  fireEvent.mouseDown(screen.getByRole("combobox", { name: models.column.source }));
  fireEvent.click(await screen.findByText(models.register.localPath));
  return bodies;
}

for (const problem of ["config.json: invalid JSON", "model directory holds no files", "unfinished download: model.part", "model check returned no report"]) {
  test(`local force survives a failed preview and displays its result: ${problem}`, async () => {
    const bodies = await registerLocal(oneLocal);
    api.previewLocalModel = (async () => { throw new Error(problem); }) as never;
    api.registerLocalModel = (async (body: unknown) => { bodies.push(body); return { registration_warning: problem }; }) as never;
    fireEvent.mouseDown(await screen.findByRole("combobox", { name: models.detail.node }));
    fireEvent.click(await screen.findByText("gpu3"));
    fireEvent.change(screen.getByPlaceholderText("/models/Qwen/Qwen3-8B"), { target: { value: "/models/custom" } });
    fireEvent.click(screen.getByRole("button", { name: models.register.parsePreview }));
    await screen.findByText(problem);
    assert.equal(bodies.length, 0);
    fireEvent.click(screen.getByRole("checkbox", { name: models.register.forceDirectory }));
    fireEvent.click(screen.getByRole("button", { name: new RegExp(`${models.register.forceConfirm}$`) }));
    await waitFor(() => assert.equal(bodies.length, 1));
    assert.equal((bodies[0] as { force: boolean }).force, true);
    assert.ok((await screen.findAllByText(problem)).length > 0);
  });
}

test("changing a local path clears force and stale diagnostics", async () => {
  await registerLocal(oneLocal);
  const path = screen.getByPlaceholderText("/models/Qwen/Qwen3-8B");
  fireEvent.change(path, { target: { value: "/models/a" } });
  fireEvent.click(screen.getByRole("checkbox", { name: models.register.forceDirectory }));
  fireEvent.change(path, { target: { value: "/models/b" } });
  assert.equal((screen.getByRole("checkbox", { name: models.register.forceDirectory }) as HTMLInputElement).checked, false);
});

test("an existing model path sends force and displays the warning", async () => {
  api.storages = (async () => list(oneLocal)) as never;
  const calls: unknown[][] = [];
  api.registerModelPath = (async (...args: unknown[]) => { calls.push(args); return { status: "registered", registration_warning: "missing shard" }; }) as never;
  renderPath(); await fillPath();
  fireEvent.click(screen.getByRole("checkbox", { name: models.register.forceDirectory }));
  fireEvent.click(screen.getByRole("button", { name: models.register.forceConfirm }));
  await waitFor(() => assert.equal(calls.length, 1));
  assert.deepEqual(calls[0], [9, "n1", "/models/qwen", undefined, true]);
  const warningVisible = Boolean(await screen.findByText("missing shard"));
  assert.equal(warningVisible, true, "registration warning is visible");
});

test("manual storage registration can retry the same checked directory with force", async () => {
  const calls: unknown[] = [];
  let registered = 0;
  api.importStorage = (async (_id: number, items: { force?: boolean }[]) => {
    calls.push(items);
    return items[0].force ? { imported: [{ rel_path: "custom", model_id: 4, registration_warning: "missing weights" }], failed: [] } : { imported: [], failed: [{ rel_path: "custom", error: "missing weights" }] };
  }) as never;
  render(<I18nextProvider i18n={i18n}><RegisterStorageModelModal storageId={3} onClose={() => {}} onRegistered={() => { registered++; }} /></I18nextProvider>);
  fireEvent.change(screen.getByLabelText(models.register.relativePath), { target: { value: "custom" } });
  fireEvent.click(screen.getByRole("button", { name: models.register.confirm }));
  await screen.findByText("missing weights");
  assert.equal(registered, 0);
  fireEvent.click(screen.getByRole("checkbox", { name: models.register.forceDirectory }));
  fireEvent.click(screen.getByRole("button", { name: new RegExp(`${models.register.forceConfirm}$`) }));
  await waitFor(() => assert.equal(registered, 1));
  assert.deepEqual(calls, [[{ rel_path: "custom" }], [{ rel_path: "custom", force: true }]]);
});
