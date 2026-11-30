import { useSearchParams } from "react-router-dom";

// A list page's filters live in its address, named as its list API's query
// parameters and its column keys, values comma separated (?state=offline,online),
// so a link can open the list already filtered. Values are kept as written:
// which are valid is the server's to say.

/** The values an address gives the list parameter key. */
export function listParamValues(params: URLSearchParams, key: string): string[] {
  return [...new Set((params.get(key) ?? "").split(",").map((value) => value.trim()).filter(Boolean))];
}

/** params with each of keys set to its values in next (joined by commas), or removed when it has none. */
export function withListParams(params: URLSearchParams, keys: readonly string[], next: Record<string, string[] | undefined>): URLSearchParams {
  const out = new URLSearchParams(params);
  for (const key of keys) {
    const values = next[key] ?? [];
    if (values.length) out.set(key, values.join(",")); else out.delete(key);
  }
  return out;
}

/**
 * A list page's filters kept in its address: each of keys read as listParamValues
 * (absent when it has none), and set by writing them back with replace, so the
 * back button does not step through every filter change. The overview's counts
 * open their lists filtered through it (/deployments?state=failed), and a
 * detail drawer that writes its own parameter with withListParams keeps the
 * filters, so closing it returns to the same list.
 */
export function useAddressFilters(keys: readonly string[]): [Record<string, string[]>, (next: Record<string, string[] | undefined>) => void] {
  const [searchParams, setSearchParams] = useSearchParams();
  const filters = Object.fromEntries(keys.map((key) => [key, listParamValues(searchParams, key)] as const).filter(([, values]) => values.length));
  const setFilters = (next: Record<string, string[] | undefined>) => {
    const params = withListParams(searchParams, keys, next);
    if (params.toString() !== searchParams.toString()) setSearchParams(params, { replace: true });
  };
  return [filters, setFilters];
}
