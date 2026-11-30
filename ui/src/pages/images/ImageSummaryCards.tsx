import { useTranslation } from "react-i18next";

type Props = {
  seriesCount?: number;
  totalVersions?: number;
  distributed?: number;
};

export default function ImageSummaryCards({
  seriesCount,
  totalVersions,
  distributed,
}: Props) {
  const { t } = useTranslation("images");
  const items = [
    { key: "series", value: seriesCount ?? "—" },
    { key: "images", value: totalVersions ?? "—" },
    { key: "distributed", value: distributed ?? "—" },
  ];

  return (
    <div
      className="model-summary-strip model-summary-inline image-summary-strip"
      role="group"
      aria-label={t("page.summary.aria")}
    >
      {items.map(({ key, value }) => (
        <div
          key={key}
          className="model-summary-item"
          data-testid={`image-summary-${key}`}
        >
          <span>{t(`page.summary.${key}`)}</span>
          <strong data-testid="image-summary-value">{value}</strong>
        </div>
      ))}
    </div>
  );
}
