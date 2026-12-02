/**
 * 元数据编辑的纯逻辑测试。
 *
 * 这里钉的三条都是"少发一次请求/少写一次库"的规则，组件测试证明不了它们：
 *   - 没有实际变化时 PATCH 必须是 null（每保存一次都会推进 row_version）；
 *   - 显示名保存前 trim（否则会写出带首尾空格的库值）；
 *   - 合并保存结果时**不能**用响应整体替换详情（PATCH 响应里的 versions 是可选的）。
 */

import { describe, expect, it } from 'vitest';

import type { ModelDetail } from './metadata';
import {
  canEditMetadata,
  emptyDraft,
  isControlledTag,
  mergeMetadataResult,
  metadataPatch,
  tagLabel,
} from './metadata';

const detail = (input: Partial<ModelDetail> = {}): ModelDetail => ({
  id: 'mdl-1',
  displayName: '初音未来',
  state: 'published',
  rowVersion: 7,
  updatedAt: '2026-01-01T00:00:00Z',
  tags: [{ id: 'tag-a', type: 'author', name: 'Miku', canonical: 'miku' }],
  capability: { indexed: 'ok', static: 'ok', wheel: 'ok' },
  groupKey: 'g',
  groupTitle: '初音未来',
  sourceId: 'src-a',
  sourceStatus: 'active',
  versionLabel: '1.0',
  versionSort: 1,
  versionCount: 1,
  ...input,
});

describe('metadataPatch', () => {
  it('没有任何改动时返回 null（不推进 row_version）', () => {
    expect(metadataPatch(detail(), emptyDraft(detail()))).toBeNull();
    // 只有首尾空白不同也算"没改"：保存时会 trim 成同一个值。
    expect(metadataPatch(detail(), { displayName: '  初音未来  ', add: [], remove: [] })).toBeNull();
  });

  it('显示名 trim 后写入', () => {
    expect(metadataPatch(detail(), { displayName: '  初音未来 2026  ', add: [], remove: [] })).toEqual({
      displayName: '初音未来 2026',
    });
  });

  it('新增与移除标签各自成为字段', () => {
    const patch = metadataPatch(detail(), {
      displayName: '初音未来',
      add: [{ id: 'tag-b', name: 'cc', type: 'custom' }],
      remove: ['tag-a'],
    });
    expect(patch).toEqual({ addTags: ['tag-b'], removeTags: ['tag-a'] });
  });

  it('三类改动可以同时发生', () => {
    const patch = metadataPatch(detail(), {
      displayName: '新名字',
      add: [{ id: 'tag-b', name: 'cc', type: 'custom' }],
      remove: ['tag-a'],
    });
    expect(patch).toEqual({ displayName: '新名字', addTags: ['tag-b'], removeTags: ['tag-a'] });
  });
});

describe('受控标签与权限', () => {
  it('年龄分级是受控标签，其余不是', () => {
    expect(isControlledTag({ type: 'rating' })).toBe(true);
    for (const type of ['author', 'work', 'character', 'custom'] as const) {
      expect(isControlledTag({ type })).toBe(false);
    }
  });

  it('只有编辑者及以上能改元数据', () => {
    expect(canEditMetadata('viewer')).toBe(false);
    expect(canEditMetadata(undefined)).toBe(false);
    expect(canEditMetadata('editor')).toBe(true);
    expect(canEditMetadata('admin')).toBe(true);
  });

  it('tagLabel 带上类型（同名不同类的标签才区分得开）', () => {
    expect(tagLabel({ id: 't', type: 'work', name: '初音', canonical: '初音' })).toBe('work:初音');
  });
});

describe('mergeMetadataResult', () => {
  it('保留详情里 PATCH 不会回传的字段（版本列表）', () => {
    const previous = detail({
      versions: [
        { modelId: 'mdl-1', versionLabel: '1.0', versionSort: 1, state: 'published', capability: { indexed: 'ok', static: 'ok', wheel: 'ok' }, isCurrent: true },
      ],
    });
    // 服务端这次没回 versions（契约里是可选的）。
    const next = detail({ displayName: '新名字', rowVersion: 8, tags: [] });
    const merged = mergeMetadataResult(previous, next);

    expect(merged.displayName).toBe('新名字');
    expect(merged.rowVersion).toBe(8);
    expect(merged.tags).toEqual([]);
    expect(merged.versions).toHaveLength(1);
  });
});

// 策略代次变化属于"可见集合可能已变"，由 App/DetailPage 的接线负责（见 DetailPage.test.tsx
// 的"代次变化会重取详情"用例）；纯逻辑层没有可测的分支，这里只留一句指引避免重复实现。
