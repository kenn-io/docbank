import { localPreferenceStorage } from "./browser-storage.js";
import type { Node } from "./generated/docbank.js";
import { fileTypeLabel } from "./fileType.js";
import type { Query } from "./query.js";

export type SortDirection = "asc" | "desc";
export type SortField = "relevance" | "name" | "path" | "type" | "size" | "modified";
export type SortableRow = { node: Node; path: string };
export type SearchView = {
  sortField: SortField;
  sortDirection: SortDirection;
  selectedID: number | undefined;
};

export type KeptSort = { field: "name" | "type" | "size" | "modified"; direction: SortDirection };

const sortKey = "docbank.fileListSort";

// A saved sort is `field:direction` for a column a folder offers; anything else means Name order.
export function readSavedSort(): KeptSort | undefined {
  try {
    const match = /^(name|type|size|modified):(asc|desc)$/.exec(
      localPreferenceStorage()?.getItem(sortKey) ?? "",
    );
    return match
      ? { field: match[1] as KeptSort["field"], direction: match[2] as SortDirection }
      : undefined;
  } catch {
    return undefined;
  }
}

export function saveSort(sort: KeptSort): void {
  try {
    localPreferenceStorage()?.setItem(sortKey, `${sort.field}:${sort.direction}`);
  } catch {
    /* Browser storage is optional. */
  }
}

// The file list column for an Advanced sort field. Document date has none.
export function columnSortField(field: Query["sort"]["field"]): SortField | undefined {
  const fields: Partial<Record<Query["sort"]["field"], SortField>> = {
    name: "name",
    path: "path",
    modified_at: "modified",
    media_type: "type",
    size: "size",
  };
  return fields[field];
}

export function orderRows<Row extends SortableRow>(
  rows: readonly Row[],
  field: SortField,
  direction: SortDirection,
): Row[] {
  const ordered = [...rows];
  if (field === "relevance") return ordered;

  ordered.sort((left, right) => {
    if (left.node.kind !== right.node.kind) return left.node.kind === "dir" ? -1 : 1;

    let result = 0;
    if (field === "size") result = left.node.size - right.node.size;
    else if (field === "modified") {
      result = left.node.modified_at.localeCompare(right.node.modified_at);
    } else if (field === "type") {
      result = fileTypeLabel(left.node.kind, left.node.mime_type).localeCompare(
        fileTypeLabel(right.node.kind, right.node.mime_type),
      );
      // Names stay A to Z inside a type, whichever way the types run.
      if (result === 0)
        return left.node.name.localeCompare(right.node.name) || left.node.id - right.node.id;
    } else {
      const leftName = field === "path" ? left.path : left.node.name;
      const rightName = field === "path" ? right.path : right.node.name;
      result = leftName.localeCompare(rightName);
    }
    if (result === 0) result = left.node.id - right.node.id;
    return direction === "asc" ? result : -result;
  });
  return ordered;
}

export function reconcileSearchView<Row extends SortableRow>(
  rows: readonly Row[],
  query: string,
  previousQuery: string,
  previousSortField: SortField,
  previousSortDirection: SortDirection,
  previousSelectedID: number | undefined,
): SearchView {
  const refreshing = query === previousQuery;
  const sortField = refreshing ? previousSortField : "relevance";
  const sortDirection = refreshing ? previousSortDirection : "asc";
  const ordered = orderRows(rows, sortField, sortDirection);
  const selectedID =
    refreshing && rows.some((row) => row.node.id === previousSelectedID)
      ? previousSelectedID
      : ordered[0]?.node.id;
  return { sortField, sortDirection, selectedID };
}
