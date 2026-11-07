import { useState } from "react";
import { Alert, Checkbox, Input, Modal, Space, Typography, message } from "antd";
import { useTranslation } from "react-i18next";
import { api } from "../../api";

export default function RegisterStorageModelModal({ storageId, onClose, onRegistered }: {
  storageId: number;
  onClose: () => void;
  onRegistered: () => void;
}) {
  const { t } = useTranslation("models");
  const [path, setPath] = useState("");
  const [force, setForce] = useState(false);
  const [busy, setBusy] = useState(false);
  const [problem, setProblem] = useState("");
  const submit = async () => {
    setBusy(true);
    setProblem("");
    try {
      const result = await api.importStorage(storageId, [{ rel_path: path.trim(), ...(force ? { force: true } : {}) }]);
      if (result.failed.length > 0) { setProblem(result.failed[0].error || t("register.inspectionWarning")); return; }
      for (const item of result.imported) if (item.registration_warning) message.warning(item.registration_warning, 10);
      message.success(t("register.registered"));
      onRegistered();
      onClose();
    } catch (error) {
      setProblem((error as Error).message);
    } finally {
      setBusy(false);
    }
  };
  return <Modal open title={t("register.manualDirectory")} onCancel={onClose} onOk={() => void submit()} confirmLoading={busy}
    okText={t(force ? "register.forceConfirm" : "register.confirm")} okButtonProps={{ disabled: !path.trim() }}>
    <Space direction="vertical" style={{ width: "100%" }}>
      <label htmlFor="storage-model-path">{t("register.relativePath")}</label>
      <Input id="storage-model-path" value={path} disabled={busy} onChange={(event) => { setPath(event.target.value); setForce(false); setProblem(""); }} />
      {problem && <Alert type="warning" showIcon message={t("register.inspectionWarning")} description={<div style={{ whiteSpace: "pre-wrap" }}>{problem}</div>} />}
      <Checkbox checked={force} disabled={busy} onChange={(event) => setForce(event.target.checked)}>{t("register.forceDirectory")}</Checkbox>
      <Typography.Text type="secondary">{t("register.forceHelp")}</Typography.Text>
    </Space>
  </Modal>;
}
