import { createI18n } from "./helpers/dom.ts";
import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import type { DetectedTemplateChip, InferenceTemplateChip, TemplateChipResolution, TemplateChipVendorProfile } from "../src/api";
const { api } = await import("../src/api");
const { i18n } = await createI18n(["inferenceTemplates"]);
const { cleanup, render, screen, waitFor } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { TemplateChipPicker } = await import("../src/pages/inferenceTemplates/TemplateChipPicker");
const { CustomChipForm } = await import("../src/pages/inferenceTemplates/CustomChipForm");
afterEach(cleanup);

const wrap = (children: React.ReactNode) => <I18nextProvider i18n={i18n}>{children}</I18nextProvider>;

const catalog: InferenceTemplateChip[] = [
  { key: "v1~nvidia~aDEwMA~9~", vendor: "nvidia", name: "NVIDIA H100", display_name: "H100", cc: 9, category: "data-center", architecture: "Hopper" },
  { key: "v1~ascend~OTEwYg~~", vendor: "ascend", name: "Ascend 910B", display_name: "910B", category: "domestic", architecture: "Ascend" },
];

const profiles: TemplateChipVendorProfile[] = [
  {
    vendor: "nvidia",
    extra_field: "cc",
    extra_required: true,
    allow_manual_extra: true,
    presets: [{ id: "hopper", architecture: "Hopper", value: "9", examples: ["H100", "H20"] }],
  },
  { vendor: "ascend" },
];

test("adding then deleting a new custom draft leaves changed=false and Cancel closes without discard confirmation", async () => {
  const originalResolve = api.resolveInferenceTemplateChip;
  api.resolveInferenceTemplateChip = (async (params) => {
    if (!params?.name) return { status: "profiles", vendor_profiles: profiles };
    return {
      status: "custom_valid",
      chip: { key: "v1~ascend~OTEwYzM~~", vendor: "ascend", name: "910C3", display_name: "910C3" },
      match_preview: { models: 0, deployable: 0 },
    };
  }) as typeof api.resolveInferenceTemplateChip;

  let closed = 0;
  try {
    render(wrap(
      <TemplateChipPicker
        catalog={catalog}
        existing={[]}
        detectedKeys={new Set()}
        vendorProfiles={profiles}
        onClose={() => { closed++; }}
        onApply={() => {}}
      />,
    ));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(screen.getByRole("button", { name: "Ascend", exact: true }));
    await user.click(screen.getByRole("button", { name: "Add custom model" }));
    await user.type(screen.getByRole("textbox", { name: "Chip model name" }), "910C3");
    await waitFor(() => assert.equal(screen.getByRole("button", { name: "Add to watched" }).hasAttribute("disabled"), false));
    await user.click(screen.getByRole("button", { name: "Add to watched" }));

    assert.ok(await screen.findByRole("button", { name: "Edit 910C3" }));
    await user.click(screen.getByRole("button", { name: "Delete 910C3" }));
    assert.equal(screen.queryByRole("button", { name: "Delete 910C3" }), null);
    assert.equal(screen.getByRole("button", { name: "Save", exact: true }).hasAttribute("disabled"), true);

    await user.click(screen.getByRole("button", { name: "Cancel", exact: true }));
    assert.equal(closed, 1);
    assert.equal(screen.queryByText(/Discard unsaved/i), null);
  } finally {
    api.resolveInferenceTemplateChip = originalResolve;
  }
});

test("CustomChipForm blocks submission while vendor_profiles are loading and ignores stale submit resolution after cancel", async () => {
  const originalResolve = api.resolveInferenceTemplateChip;
  let resolveSubmit: ((res: TemplateChipResolution) => void) | undefined;
  let submitted = 0;
  api.resolveInferenceTemplateChip = ((params) => {
    if (!params?.name) return Promise.resolve({ status: "profiles", vendor_profiles: profiles });
    return new Promise<TemplateChipResolution>((resolve) => {
      resolveSubmit = resolve;
    });
  }) as typeof api.resolveInferenceTemplateChip;

  try {
    // 1. While profilesLoading is true, submit stays disabled.
    const { rerender, unmount } = render(wrap(
      <CustomChipForm
        profiles={[]}
        profilesLoading
        initialVendor="ascend"
        onCancel={() => {}}
        onSubmitCustom={() => { submitted++; }}
        onSelectSuggested={() => {}}
      />,
    ));
    assert.equal(screen.getByRole("button", { name: "Add to watched" }).hasAttribute("disabled"), true);

    // 2. Once profiles arrive, submitting and unmounting before the resolve completes must NOT call onSubmitCustom.
    rerender(wrap(
      <CustomChipForm
        profiles={profiles}
        profilesLoading={false}
        initialVendor="ascend"
        onCancel={() => {}}
        onSubmitCustom={() => { submitted++; }}
        onSelectSuggested={() => {}}
      />,
    ));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.type(screen.getByRole("textbox", { name: "Chip model name" }), "910C3");
    await user.click(screen.getByRole("button", { name: "Add to watched" }));
    await waitFor(() => assert.ok(resolveSubmit));

    unmount();
    resolveSubmit!({
      status: "custom_valid",
      chip: { key: "v1~ascend~OTEwYzM~~", vendor: "ascend", name: "910C3", display_name: "910C3" },
    });
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(submitted, 0);
  } finally {
    api.resolveInferenceTemplateChip = originalResolve;
  }
});

test("multiple custom chips expose distinct per-chip Edit and Delete aria labels", async () => {
  const customA: DetectedTemplateChip = { key: "v1~ascend~OTEwYzM~~", vendor: "ascend", name: "910C3", display_name: "910C3", source: "custom" };
  const customB: DetectedTemplateChip = { key: "v1~ascend~OTEwYzQ~~", vendor: "ascend", name: "910C4", display_name: "910C4", source: "custom" };
  render(wrap(
    <TemplateChipPicker
      catalog={catalog}
      existing={[customA, customB]}
      detectedKeys={new Set()}
      vendorProfiles={profiles}
      onClose={() => {}}
      onApply={() => {}}
    />,
  ));
  const user = userEvent.setup();
  await user.click(screen.getByRole("button", { name: "Ascend", exact: true }));
  assert.ok(screen.getByRole("button", { name: "Edit 910C3" }));
  assert.ok(screen.getByRole("button", { name: "Edit 910C4" }));
  assert.ok(screen.getByRole("button", { name: "Delete 910C3" }));
  assert.ok(screen.getByRole("button", { name: "Delete 910C4" }));
});
