import { useTranslation } from "react-i18next";
import type { EvaluateResponse, InferenceSpec } from "../../api";
import CopyButton from "../../components/CopyButton";
import { Badge } from "../../components/ui/badge";
import { Spinner } from "../../ui-kit/Spinner";
import { predicateLabel } from "../inferenceTemplateFlat";
import { SpecAssets, SpecModels } from "./SpecDependencies";
import { SpecDetailRow, SpecDetailTable } from "./SpecDetailTable";

function CopyableValue({ value }: { value: string }) {
  const { t } = useTranslation("inferenceTemplates");
  return <span>{value}<CopyButton className="-my-1 ml-1 align-middle text-fg-brand" size="xs" label={t("runtime.copy", { field: value })} text={value} /></span>;
}

export default function SpecRuntime({ spec, preview, loading }: {
  spec: InferenceSpec; preview?: EvaluateResponse; loading: boolean;
}) {
  const { t } = useTranslation("inferenceTemplates");
  const commandTitle = t("flat.commandPreview");
  return <div className="flex min-w-0 flex-col gap-4">
    <SpecDetailTable label={t("detail.configuration")}>
      <SpecDetailRow label={t("flat.specID")}><CopyableValue value={spec.name} /></SpecDetailRow>
      <SpecDetailRow label={t("flat.gpus")}><code className="rounded-sm border border-border bg-surface-raised px-1 text-label">{predicateLabel(spec)}</code></SpecDetailRow>
      {spec.api?.health_endpoint && <SpecDetailRow label={t("facts.health")}><code>{spec.api.health_endpoint}</code></SpecDetailRow>}
      {!!spec.image_sources?.length && <SpecDetailRow label={t("flat.imageSources")}>
        <div className="flex flex-col gap-1">{spec.image_sources.map(source => <CopyableValue key={source} value={source} />)}</div>
      </SpecDetailRow>}
      <SpecDetailRow label={t("facts.primaryWeightSources")}>
        <div className="flex flex-col gap-1.5">
          {spec.weight_sources.map((source, index) => <div key={`${source.provider}:${source.repo_id}:${index}`} className="flex flex-wrap items-center gap-2">
            <Badge size="sm" color={source.provider.toLowerCase() === "modelscope" ? "green" : "blue"}>
              {t(`weightSources.${source.provider.toLowerCase()}`, { defaultValue: source.provider })}
            </Badge>
            <CopyableValue value={source.repo_id} />
            {source.revision && <span className="text-fg-muted">@{source.revision}</span>}
            {source.subfolder && <span className="text-fg-muted">/{source.subfolder}</span>}
          </div>)}
        </div>
      </SpecDetailRow>
      <SpecModels components={spec.components} />
      <SpecDetailRow label="env"><pre className="m-0 whitespace-pre-wrap">{JSON.stringify(spec.env || {}, null, 2)}</pre></SpecDetailRow>
      <SpecDetailRow label="pre_start"><pre className="m-0 whitespace-pre-wrap">{spec.pre_start_script || JSON.stringify(spec.pre_start_argv || [], null, 2)}</pre></SpecDetailRow>
    </SpecDetailTable>
    <h5 className="m-0 text-base font-semibold">{commandTitle}</h5>
    {loading ? <span className="[&_[role=status]>span:last-child]:sr-only"><Spinner label={t("runtime.previewLoading")} /></span> : preview &&
      <pre className="template-command-preview" aria-label={commandTitle}>{JSON.stringify(preview.command || [...(preview.entrypoint || []), ...(preview.argv || [])], null, 2)}</pre>}
    <SpecAssets assets={spec.assets} />
  </div>;
}
