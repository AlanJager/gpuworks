import { useRef, useState } from "react";
import { useForm } from "react-hook-form";
import { useTranslation } from "react-i18next";
import { api, type Node } from "../api";
import { ConfirmPopover } from "../ui-kit/ConfirmPopover";
import { message } from "../ui-kit/feedback";
import { FormField } from "../ui-kit/form/FormField";
import { formSubmit } from "../ui-kit/form/submit";
import { Button } from "./ui/button";
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from "./ui/dialog";
import { Input } from "./ui/input";

type Updated = (node: Node) => void;
type Values = { address: string };
const DIALOG_STYLE = { width: "min(520px, calc(100vw - 32px))", maxWidth: "calc(100vw - 32px)" };

/** The copy of one address editor, a key prefix in the nodes namespace. */
type EditorCopy = "serverURLEdit" | "serverDialAddressEdit";

// AddressEditor is an address with an Edit action that opens a one-field
// dialog. The dialog stays open while a save is in flight, so a failure is
// reported against what the operator just entered.
function AddressEditor({ value, editable, copy, hint, placeholder, save }: {
  value?: string;
  editable?: boolean;
  copy: EditorCopy;
  hint: string;
  placeholder: string;
  save: (address: string) => Promise<void>;
}) {
  const { t } = useTranslation("nodes");
  const { t: tCommon } = useTranslation("common");
  const form = useForm<Values>({ shouldFocusError: false, defaultValues: { address: "" } });
  const formRef = useRef<HTMLFormElement>(null);
  const [open, setOpen] = useState(false);
  const [saving, setSaving] = useState(false);

  const submit = async (values: Values) => {
    setSaving(true);
    try {
      await save(values.address.trim());
      setOpen(false);
    } catch (error) {
      message.error(t(`${copy}.saveFailed`, { detail: (error as Error).message }));
    } finally {
      setSaving(false);
    }
  };

  return (
    <>
      <span>{value || "—"}</span>
      {editable && (
        <Button variant="tertiary" size="sm" onClick={() => { form.reset({ address: value ?? "" }); setOpen(true); }}>
          {t(`${copy}.edit`)}
        </Button>
      )}
      <Dialog open={open} onOpenChange={(next) => { if (!next && !saving) setOpen(false); }}>
        <DialogContent closeButtonLabel={tCommon("actions.close")} closeButtonDisabled={saving} style={DIALOG_STYLE}>
          <DialogHeader><DialogTitle>{t(`${copy}.title`)}</DialogTitle></DialogHeader>
          <form ref={formRef} noValidate onSubmit={formSubmit(form, () => formRef.current, submit)} className="flex flex-col gap-4">
            <FormField
              control={form.control}
              name="address"
              required
              label={t(`${copy}.label`)}
              rules={{ validate: (v: unknown) => (typeof v === "string" && v.trim() !== "") || t(`${copy}.required`) }}
            >
              {(binding) => <Input {...binding} placeholder={placeholder} />}
            </FormField>
            <p className="text-fg-muted">{hint}</p>
            <DialogFooter>
              <Button type="button" variant="ghost" disabled={saving} onClick={() => setOpen(false)}>{t(`${copy}.cancel`)}</Button>
              <Button type="submit" variant="primary" loading={saving}>{t(`${copy}.save`)}</Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>
    </>
  );
}

/**
 * The server address recorded for a node whose agent dials the server: what
 * SSH recovery reinstalls with and the reinstall command names. An
 * administrator edits it, or adopts the address the agent reports dialing
 * right now (agent_server_url, given by the server only when it differs); the
 * server never adopts that report on its own.
 */
export function NodeServerURL({ node, onUpdated }: { node: Node; onUpdated: Updated }) {
  const { t } = useTranslation("nodes");
  const save = async (address: string) => {
    const updated = await api.putNodeServerURL(node.uuid, address);
    onUpdated(updated);
    message.success(t("serverURLEdit.saved", { address: updated.server_url ?? "" }));
  };
  return (
    <span className="inline-flex flex-col gap-1">
      <span className="inline-flex items-center gap-2">
        <AddressEditor
          value={node.server_url}
          editable={node.server_url_editable}
          copy="serverURLEdit"
          hint={t("serverURLEdit.hint")}
          placeholder="https://gpuworks.example.com"
          save={save}
        />
      </span>
      {node.agent_server_url && (
        <span className="inline-flex flex-wrap items-center gap-2 text-fg-warning">
          <span>{t("serverURLEdit.agentDials", { address: node.agent_server_url })}</span>
          <ConfirmPopover
            title={t("serverURLEdit.adoptConfirm", { address: node.agent_server_url })}
            confirmText={t("serverURLEdit.adopt")}
            onConfirm={() => save(node.agent_server_url!)}
            trigger={<Button variant="tertiary" size="sm">{t("serverURLEdit.adopt")}</Button>}
          />
        </span>
      )}
    </span>
  );
}

// listenPort is the agent's listen port as the node record shows it, for the
// hint only: the server adds it to a bare host.
function listenPort(node: Node): string {
  const source = node.server_dial_listen || node.server_dial_address || "";
  const port = source.includes(":") ? source.split(":").pop() || "" : "";
  return /^\d+$/.test(port) ? port : "";
}

/**
 * The compute node address of a node the server dials, with an editor when
 * the server says it can change (server_dial_address_editable): the agent
 * never dials the server, so a node whose IP or port mapping changed is
 * pointed at here.
 */
export function NodeServerDialAddress({ node, onUpdated }: { node: Node; onUpdated: Updated }) {
  const { t } = useTranslation("nodes");
  const port = listenPort(node);
  return (
    <span className="inline-flex items-center gap-2">
      <AddressEditor
        value={node.server_dial_address}
        editable={node.server_dial_address_editable}
        copy="serverDialAddressEdit"
        hint={port ? t("serverDialAddressEdit.hint", { port }) : t("serverDialAddressEdit.hintNoPort")}
        placeholder="10.0.0.5"
        save={async (address) => {
          const updated = await api.putNodeServerDialAddress(node.uuid, address);
          onUpdated(updated);
          message.success(t("serverDialAddressEdit.saved", { address: updated.server_dial_address ?? "" }));
        }}
      />
    </span>
  );
}
