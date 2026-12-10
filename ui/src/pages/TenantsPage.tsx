import { useCallback, useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import PageHeader from "../components/PageHeader";
import ResourceTable, { type ResourceColumn } from "../components/resourceTable/ResourceTable";
import { Button } from "../components/ui/button";
import { ConsoleIcon } from "../ui-kit/consoleIcons";
import { message } from "../ui-kit/feedback";
import { Notice } from "../ui-kit/Notice";
import { Spinner } from "../ui-kit/Spinner";
import { api, type Tenant, type TenantPage } from "../api";
import { productMessageText } from "../apiError";
import { useConsoleActions } from "../extensions/featureAccess";
import { formatTime } from "../i18n/datetime";
import NotFoundPage from "./NotFoundPage";
import { CreateTenantDialog, RenameTenantDialog } from "./tenants/TenantDialogs";

const PAGE_SIZE = 20;

/**
 * TenantsPage lists the tenants and creates and renames them, for whoever the
 * console manifest lists tenants.manage to: a platform administrator (ADR
 * 0136 decision 11.7). Whether a tenant can be created, why not, and what
 * may be done to each tenant all come from the server's answer.
 */
export default function TenantsPage() {
  const { t } = useTranslation("tenants");
  const { actions, settled } = useConsoleActions();
  if (!settled) return <Spinner label={t("title")} />;
  if (!actions.has("tenants.manage")) return <NotFoundPage />;
  return <TenantList />;
}

function TenantList() {
  const { t } = useTranslation("tenants");
  const { t: tCommon } = useTranslation("common");
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(PAGE_SIZE);
  const [data, setData] = useState<TenantPage>();
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<Error | null>(null);
  const [reads, setReads] = useState(0);
  const [creating, setCreating] = useState(false);
  const [renaming, setRenaming] = useState<Tenant | null>(null);
  const refresh = useCallback(() => setReads((n) => n + 1), []);

  useEffect(() => {
    const controller = new AbortController();
    setLoading(true);
    api.tenantPage(page, pageSize, controller.signal)
      .then((answer) => { setData(answer); setError(null); })
      .catch((err: unknown) => { if (!controller.signal.aborted) setError(err instanceof Error ? err : new Error(String(err))); })
      .finally(() => { if (!controller.signal.aborted) setLoading(false); });
    return () => controller.abort();
  }, [page, pageSize, reads]);

  const columns: ResourceColumn<Tenant>[] = [
    { key: "name", role: "name", title: t("column.name"), width: 220, render: (_, tenant) => tenant.name },
    { key: "slug", title: t("column.slug"), width: 160, render: (_, tenant) => <code>{tenant.slug}</code> },
    { key: "sign_in_path", title: t("column.signInPage"), width: 220, render: (_, tenant) => <code>{tenant.sign_in_path}</code> },
    { key: "state", title: t("column.state"), width: 120, render: (_, tenant) => t(`state.${tenant.state}`, { defaultValue: tenant.state }) },
    { key: "created_at", title: t("column.created"), width: 180, render: (_, tenant) => formatTime(tenant.created_at) },
    { key: "actions", role: "actions", title: t("column.actions"), width: 120, render: (_, tenant) => tenant.actions.can_rename
      ? <Button variant="ghost" size="sm" leadingIcon={ConsoleIcon.edit} aria-label={t("renameTenant", { name: tenant.name })} onClick={() => setRenaming(tenant)}>{t("rename")}</Button>
      : null },
  ];

  const refusal = data?.create_refusal;
  return (
    <div>
      <PageHeader
        title={t("title")}
        description={t("description")}
        extra={<Button variant="primary" leadingIcon={ConsoleIcon.add} disabled={!data?.actions.can_create} onClick={() => setCreating(true)}>{t("create")}</Button>}
      />
      {refusal && <Notice tone="warning" className="mb-4" title={productMessageText(tCommon, refusal)} />}
      <ResourceTable<Tenant>
        tableId="tenants"
        rowKey="id"
        columns={columns}
        data={data?.items}
        loading={loading}
        error={error}
        errorContent={error ? <Notice tone="danger" title={t("loadFailed")} action={<Button variant="secondary" size="sm" onClick={refresh}>{tCommon("actions.retry")}</Button>}>{error.message}</Notice> : undefined}
        onRefresh={refresh}
        pagination={{ current: page, pageSize, total: data?.total ?? 0, onChange: (next, size) => { setPage(next); setPageSize(size); } }}
      />
      <CreateTenantDialog
        open={creating}
        onClose={() => setCreating(false)}
        onRefused={refresh}
        onCreated={(tenant) => {
          setCreating(false);
          message.success(t("created", { name: tenant.name, path: tenant.sign_in_path }));
          refresh();
        }}
      />
      <RenameTenantDialog
        tenant={renaming}
        onClose={() => setRenaming(null)}
        onRenamed={() => {
          setRenaming(null);
          message.success(t("renamed"));
          refresh();
        }}
      />
    </div>
  );
}
