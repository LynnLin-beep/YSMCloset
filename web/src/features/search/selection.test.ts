/**
 * 批量选择与切批的纯逻辑测试。
 *
 * 这里的每条规则都会直接影响"改了哪些模型"：选错的版本号会让服务端 412（整批失败），
 * 切批算错会让第 101 项永远改不到。
 */

import { describe, expect, it } from 'vitest';

import { chunkSelection, toggleAllVisible, toggleSelection } from './selection';

const visible = [
  { id: 'm1', rowVersion: 1 },
  { id: 'm2', rowVersion: 2 },
];

describe('toggleSelection', () => {
  it('记录选中那一刻的 rowVersion，再次点击移除', () => {
    const once = toggleSelection(new Map(), 'm1', 7);
    expect(once.get('m1')).toBe(7);
    const twice = toggleSelection(once, 'm1', 7);
    expect(twice.has('m1')).toBe(false);
  });

  it('不改原 Map（React 状态更新不做原地修改）', () => {
    const current = new Map<string, number>();
    toggleSelection(current, 'm1', 1);
    expect(current.size).toBe(0);
  });
});

describe('toggleAllVisible', () => {
  it('本页未全选时全选，已全选时全不选', () => {
    const all = toggleAllVisible(new Map(), visible);
    expect([...all.keys()].sort()).toEqual(['m1', 'm2']);
    const none = toggleAllVisible(all, visible);
    expect(none.size).toBe(0);
  });

  it('只影响本页已加载项，跨页已选保持不动', () => {
    const current = new Map([['m9', 9]]);
    const next = toggleAllVisible(current, visible);
    expect(next.get('m9')).toBe(9);
    expect(next.size).toBe(3);
  });
});

describe('chunkSelection', () => {
  it('超过 100 项按上限切批（服务端超限是整批 422）', () => {
    const many = new Map<string, number>();
    for (let i = 0; i < 150; i += 1) {
      many.set(`m${i}`, i);
    }
    const batches = chunkSelection(many, 100);
    expect(batches).toHaveLength(2);
    expect(batches[0]).toHaveLength(100);
    expect(batches[1]).toHaveLength(50);
    // 顺序稳定，且两项都带上各自的 rowVersion。
    expect(batches[0]?.[0]).toEqual({ modelId: 'm0', expectedRowVersion: 0 });
    expect(batches[1]?.[49]).toEqual({ modelId: 'm149', expectedRowVersion: 149 });
  });

  it('空选择不产生批次', () => {
    expect(chunkSelection(new Map(), 100)).toEqual([]);
  });
});
