import type { TFunction } from "i18next";
import type { AttentionItem, AttentionObject } from "../../api";

// Where an attention item of the server's leads: the page of the list it
// names, with its filter written into the address as given, and for one of
// its things that thing's detail on that page. Which things need attention,
// how many, and the filter are the server's (GET /dashboard/attention).

/** The console page of each list an item can name. */
const LIST_PAGES: Record<string, string> = {
  nodes: "/nodes",
  gpus: "/gpus",
  deployments: "/deployments",
  providers: "/providers",
  kube_clusters: "/providers",
  slurm_clusters: "/providers",
};

/** Whether the console has a page for the item's list; an item of a list it does not know is not shown. */
export const hasAttentionPage = (item: AttentionItem) => item.list in LIST_PAGES;

/** The item's filter as the address's query, each parameter's values joined by commas. */
function filterParams(item: AttentionItem): URLSearchParams {
  const params = new URLSearchParams();
  for (const [name, values] of Object.entries(item.filter)) params.set(name, values.join(","));
  return params;
}

const withQuery = (path: string, params: URLSearchParams) => {
  const query = params.toString();
  return query ? `${path}?${query}` : path;
};

/** The item's list, filtered to exactly its things. */
export const attentionListLink = (item: AttentionItem) => withQuery(LIST_PAGES[item.list], filterParams(item));

/** One thing of the item: its detail over the filtered list (the node's drawer opens from the link's state). */
export function attentionObjectLink(item: AttentionItem, object: AttentionObject): { to: string; state?: { nodeUUID: string } } {
  const params = filterParams(item);
  const path = LIST_PAGES[item.list];
  // A cluster connected on its own is a row of the platforms page, and its object says so.
  const list = object.list && LIST_PAGES[object.list] ? object.list : item.list;
  if (!object.id) return { to: withQuery(path, params) };
  switch (list) {
    case "nodes":
      return { to: withQuery(path, params), state: { nodeUUID: object.id } };
    case "gpus":
      params.set("gpu", object.id);
      break;
    case "deployments":
      params.set("deployment", object.id);
      break;
    case "providers":
      params.set("open", `p${object.id}`);
      break;
    case "kube_clusters":
    case "slurm_clusters":
      // A cluster connected from an account is listed under the account's row.
      if (object.provider_id != null) {
        params.set("open", `p${object.provider_id}`);
        params.set("cluster", object.id);
      } else params.set("open", `${list === "slurm_clusters" ? "s" : "k"}${object.id}`);
      break;
  }
  return { to: withQuery(path, params) };
}

/** The item's words: its group label (with its count), or the kind and reason of one of its things. */
export function attentionText(t: TFunction, item: AttentionItem, part: "group" | "kind" | "reason", count?: string): string {
  // An account's platform type names the item (public or private cloud), as the filter it opens says.
  const type = item.filter.category?.[0];
  return t(`overview.attentionItems.${item.code}.${item.list}.${part}`, {
    count, category: type ? t(`overview.attentionCategory.${type}`, { defaultValue: type }) : "",
    defaultValue: item.code,
  });
}
