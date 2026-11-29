import { useCallback, useEffect, useRef } from "react";
import { useSearchParams } from "react-router-dom";
import type { ImageSeries } from "../../api";

const positive = (value: string | null) => {
  const n = Number(value);
  return Number.isInteger(n) && n > 0 ? n : 0;
};

/**
 * useImageDeepLink opens the series an address names: /images?series=3 opens
 * that series' drawer, and /images?series=3&version=7 also selects the
 * version, which shows where it is on the nodes. Another page links here to
 * hand the operator one image's node distribution.
 *
 * The address is applied once the series list has answered, and once per
 * address: what the operator opens afterwards is theirs. A series the list
 * does not hold calls missing. clear takes the names out of the address, so
 * closing the drawer does not open it again.
 */
export function useImageDeepLink(
  series: ImageSeries[] | undefined,
  open: (series: ImageSeries, versionID: number | null) => void,
  missing: () => void,
): { clear: () => void } {
  const [params, setParams] = useSearchParams();
  const seriesID = positive(params.get("series"));
  const versionID = positive(params.get("version"));
  const applied = useRef("");
  const openRef = useRef(open);
  openRef.current = open;
  const missingRef = useRef(missing);
  missingRef.current = missing;

  const clear = useCallback(() => {
    setParams((current) => {
      if (!current.has("series") && !current.has("version")) return current;
      const next = new URLSearchParams(current);
      next.delete("series");
      next.delete("version");
      return next;
    }, { replace: true });
  }, [setParams]);

  useEffect(() => {
    const key = `${seriesID}:${versionID}`;
    if (!seriesID || !series || applied.current === key) return;
    applied.current = key;
    const row = series.find((item) => item.id === seriesID);
    if (!row) {
      missingRef.current();
      clear();
      return;
    }
    openRef.current(row, versionID || null);
  }, [seriesID, versionID, series, clear]);

  return { clear };
}
