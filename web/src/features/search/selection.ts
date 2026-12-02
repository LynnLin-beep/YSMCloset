/**
 * 批量打标的选择状态：模型 ID → 选中那一刻的 row_version。
 *
 * 为什么记 row_version 而不是只记 ID：`POST /models/bulk-tag` 要求每项带
 * `expectedRowVersion`（乐观并发）。用"提交时再从当前列表里找"会拿到已经更新过的版本号，
 * 把"我看到的是旧数据"变成"我以为我改的是最新"。
 */

export interface BulkTagItem {
  readonly modelId: string;
  readonly expectedRowVersion: number;
}

/** 选中/取消一项；返回新的 Map（React 状态更新不做原地修改）。 */
export function toggleSelection(
  current: ReadonlyMap<string, number>,
  modelId: string,
  rowVersion: number,
): Map<string, number> {
  const next = new Map(current);
  if (next.has(modelId)) {
    next.delete(modelId);
  } else {
    next.set(modelId, rowVersion);
  }
  return next;
}

/** 当前页全选/全不选；已选里的其它页项保持不动。 */
export function toggleAllVisible(
  current: ReadonlyMap<string, number>,
  visible: ReadonlyArray<{ readonly id: string; readonly rowVersion: number }>,
): Map<string, number> {
  const next = new Map(current);
  const allSelected = visible.length > 0 && visible.every((item) => next.has(item.id));
  for (const item of visible) {
    if (allSelected) {
      next.delete(item.id);
    } else {
      next.set(item.id, item.rowVersion);
    }
  }
  return next;
}

/**
 * 按接口上限切批（一次最多 100 项）。
 *
 * 为什么在客户端切：服务端对超限是 422 整批拒绝（不是部分成功），而用户的"选中 150 个"
 * 是合理操作。切批后每批各自失败/成功，报告里能说清"哪一批没成"。
 */
export function chunkSelection(
  current: ReadonlyMap<string, number>,
  size = 100,
): BulkTagItem[][] {
  const items: BulkTagItem[] = [...current].map(([modelId, expectedRowVersion]) => ({
    modelId,
    expectedRowVersion,
  }));
  if (size <= 0) {
    return items.length === 0 ? [] : [items];
  }
  const batches: BulkTagItem[][] = [];
  for (let start = 0; start < items.length; start += size) {
    batches.push(items.slice(start, start + size));
  }
  return batches;
}
