import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { api, type TemplateDownload } from "../../api";
import { templateChannelLabel } from "../inferenceTemplateFlat";
import CopyButton from "../../components/CopyButton";
import { Button } from "../../components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "../../components/ui/dialog";
import { OptionSelect } from "../../ui-kit/OptionSelect";
import { Segmented } from "../../ui-kit/Segmented";
import { Spinner } from "../../ui-kit/Spinner";

export default function TemplateDownloadLinks({ compact = false, initialChannel }: { compact?: boolean; initialChannel?: string }) {
  const { t } = useTranslation("inferenceTemplates");
  const [open, setOpen] = useState(false);
  return <>
    <Button variant={compact ? "link" : "secondary"} size={compact ? "sm" : "md"} onClick={() => { setOpen(true); }}>
      {t("offline.title")}
    </Button>
    {open && <Dialog open onOpenChange={setOpen}>
      <DialogContent size="lg" className="max-w-[680px]!" closeButtonLabel={t("online.close")}>
        <DialogHeader>
          <DialogTitle>{t("offline.header")}</DialogTitle>
          <DialogDescription>{t("offline.hint")}</DialogDescription>
        </DialogHeader>
        <DownloadAddresses initialChannel={initialChannel} />
      </DialogContent>
    </Dialog>}
  </>;
}

function DownloadAddresses({ initialChannel }: { initialChannel?: string }) {
  const { t } = useTranslation("inferenceTemplates");
  const [links, setLinks] = useState<TemplateDownload[]>();
  const [channel, setChannel] = useState("");
  const [source, setSource] = useState("");
  const [error, setError] = useState("");
  useEffect(() => {
    const controller = new AbortController();
    // Local metadata only. A catalog listing would require internet access.
    api.templateChannels(controller.signal).then(({ downloads = [], default_channel }) => {
      if (controller.signal.aborted) return;
      setLinks(downloads);
      setChannel(initialChannel || default_channel);
    }).catch(reason => { if (!controller.signal.aborted) setError((reason as Error).message); });
    return () => { controller.abort(); };
  }, [initialChannel]);

  if (error) return <div role="alert">{error}</div>;
  if (!links) return <Spinner label={t("page.loading")} />;
  const selected = links.find(link => link.channel === channel) ?? links[0];
  if (!selected) return <p>{t("offline.none")}</p>;
  const url = selected.urls.includes(source) ? source : selected.urls[0];
  if (!url) return <p>{t("offline.none")}</p>;
  const sources = selected.urls.map(value => ({ value, label: new URL(value).host }));
  return <div className="grid min-w-0 gap-4">
    <div className="flex flex-wrap items-center justify-between gap-2">
      <Segmented label={t("online.channel")} value={selected.channel} onChange={value => { setChannel(value); setSource(""); }}
        options={links.map(link => ({ value: link.channel, label: templateChannelLabel(link.channel) }))} />
      {sources.length > 1 && <OptionSelect aria-label={t("offline.source")} value={url} onChange={setSource} options={sources} />}
    </div>
    <div className="grid gap-2 rounded-md border border-border bg-surface-raised p-3">
      <div className="font-semibold">{t("online.version", { version: selected.version })}</div>
      <div className="flex items-start gap-2">
        <a className="flex-1 text-fg-brand underline [overflow-wrap:anywhere]" href={url} target="_blank" rel="noreferrer">{url}</a>
        <CopyButton text={url} label={t("offline.copy")} type="default" size="small">{t("offline.copy")}</CopyButton>
      </div>
      <div className="flex items-center gap-2 text-label text-fg-muted">
        <code className="[overflow-wrap:anywhere]">SHA-256 · {selected.sha256}</code>
        <CopyButton text={selected.sha256} label={t("offline.hash")} size="xs" />
      </div>
    </div>
    <div className="text-label text-fg-muted">{t("offline.known")}</div>
    <div>{t("offline.install")}</div>
  </div>;
}
