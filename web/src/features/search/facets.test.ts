import { describe, expect, it } from 'vitest';

import type { components } from '../../api/schema';
import {
  EMPTY_SELECTION,
  buildSearchParams,
  clearFacetType,
  facetParamPairs,
  initialSearchState,
  isFacetSelected,
  searchReducer,
  selectedInType,
  selectionCount,
  toggleFacet,
} from './facets';

type SearchPage = components['schemas']['SearchPage'];
type ModelSummary = components['schemas']['ModelSummary'];

// 版本分组字段（groupKey/groupTitle/versionLabel/versionSort/versionCount）在 OpenAPI 里是
// ModelSummary 的必填项：重新生成 schema.d.ts 后这里必须补齐，否则 build 的 tsc 阶段会失败。
const model = (id: string): ModelSummary => ({
  id,
  displayName: `模型 ${id}`,
  state: 'published',
  rowVersion: 1,
  updatedAt: '2026-11-18T00:00:00Z',
  tags: [],
  capability: { indexed: 'ok', static: 'ok', wheel: 'ok' },
  groupKey: `模型 ${id}`,
  groupTitle: `模型 ${id}`,
  versionLabel: '',
  versionSort: 0,
  versionCount: 1,
});

const page = (ids: string[], nextCursor?: string): SearchPage => ({
  items: ids.map(model),
  facets: { author: [], work: [], character: [], rating: [], custom: [] },
  policyEpoch: 1,
  ...(nextCursor === undefined ? {} : { nextCursor }),
});

describe('facet selection semantics', () => {
  it('ORs values within one type', () => {
    let selection = toggleFacet(EMPTY_SELECTION, 'author', 'a1');
    selection = toggleFacet(selection, 'author', 'a2');
    expect(selectedInType(selection, 'author')).toEqual(['a1', 'a2']);
    expect(selectionCount(selection)).toBe(2);
    expect(isFacetSelected(selection, 'author', 'a2')).toBe(true);
  });

  it('toggles a value off without touching other types', () => {
    let selection = toggleFacet(EMPTY_SELECTION, 'author', 'a1');
    selection = toggleFacet(selection, 'work', 'w1');
    selection = toggleFacet(selection, 'author', 'a1');
    expect(selectedInType(selection, 'author')).toEqual([]);
    expect(selectedInType(selection, 'work')).toEqual(['w1']);
  });

  it('keeps types independent (AND across types, OR inside a type)', () => {
    let selection = toggleFacet(EMPTY_SELECTION, 'author', 'a1');
    selection = toggleFacet(selection, 'author', 'a2');
    selection = toggleFacet(selection, 'work', 'w1');
    selection = toggleFacet(selection, 'rating', 'r1');

    const pairs = facetParamPairs(selection);
    expect(pairs).toEqual([
      ['author', 'a1'],
      ['author', 'a2'],
      ['work', 'w1'],
      ['rating', 'r1'],
    ]);
    // 清除一个类型不影响其他类型。
    const cleared = clearFacetType(selection, 'author');
    expect(selectedInType(cleared, 'author')).toEqual([]);
    expect(selectedInType(cleared, 'work')).toEqual(['w1']);
    expect(selectedInType(cleared, 'rating')).toEqual(['r1']);
  });

  it('deduplicates repeated selections of the same value', () => {
    const selection = toggleFacet(toggleFacet(EMPTY_SELECTION, 'custom', 'x'), 'custom', 'x');
    expect(selectedInType(selection, 'custom')).toEqual([]);
  });

  it('serialises repeated query parameters with keyword and limit', () => {
    let selection = toggleFacet(EMPTY_SELECTION, 'character', 'c1');
    selection = toggleFacet(selection, 'character', 'c2');
    const params = buildSearchParams({ q: ' 小狐 ', selection, limit: 24 });
    expect(params.getAll('character')).toEqual(['c1', 'c2']);
    expect(params.get('q')).toBe('小狐');
    expect(params.get('limit')).toBe('24');
    expect(params.get('cursor')).toBeNull();
  });

  it('maps the custom facet to the `tag` query parameter (frozen REST contract)', () => {
    let selection = toggleFacet(EMPTY_SELECTION, 'custom', 'x1');
    selection = toggleFacet(selection, 'custom', 'x2');
    selection = toggleFacet(selection, 'author', 'a1');
    expect(facetParamPairs(selection)).toEqual([
      ['author', 'a1'],
      ['tag', 'x1'],
      ['tag', 'x2'],
    ]);
    const params = buildSearchParams({ q: '', selection, limit: 24 });
    expect(params.getAll('tag')).toEqual(['x1', 'x2']);
    expect(params.getAll('custom')).toEqual([]);
  });
});

describe('search pagination state machine', () => {
  it('appends cursor pages without duplicating models', () => {
    let state = searchReducer(initialSearchState(), { type: 'loadStart', append: false });
    expect(state.status).toBe('loading');

    state = searchReducer(state, { type: 'page', page: page(['m1', 'm2'], 'cursor-2'), append: false });
    expect(state.items.map((item) => item.id)).toEqual(['m1', 'm2']);
    expect(state.nextCursor).toBe('cursor-2');
    expect(state.status).toBe('idle');

    state = searchReducer(state, { type: 'loadStart', append: true });
    expect(state.status).toBe('loadingMore');
    state = searchReducer(state, { type: 'page', page: page(['m2', 'm3']), append: true });
    expect(state.items.map((item) => item.id)).toEqual(['m1', 'm2', 'm3']);
    expect(state.nextCursor).toBeNull();
  });

  it('resets the cursor when filters change', () => {
    let state = searchReducer(initialSearchState(), { type: 'page', page: page(['m1'], 'cursor-2'), append: false });
    state = searchReducer(state, { type: 'toggle', tagType: 'author', tagId: 'a1' });
    expect(state.items).toEqual([]);
    expect(state.nextCursor).toBeNull();
    expect(selectedInType(state.selection, 'author')).toEqual(['a1']);

    state = searchReducer(state, { type: 'page', page: page(['m9'], 'cursor-3'), append: false });
    state = searchReducer(state, { type: 'setQuery', q: '新词' });
    expect(state.items).toEqual([]);
    expect(state.nextCursor).toBeNull();
    expect(state.q).toBe('新词');
  });

  it('treats 409 CURSOR_STALE as a reset plus a visible notice', () => {
    let state = searchReducer(initialSearchState(), { type: 'toggle', tagType: 'author', tagId: 'a1' });
    state = searchReducer(state, { type: 'page', page: page(['m1'], 'cursor-2'), append: false });
    state = searchReducer(state, { type: 'failure', error: { code: 'CURSOR_STALE', message: '游标已失效' } });
    expect(state.items).toEqual([]);
    expect(state.nextCursor).toBeNull();
    expect(state.cursorStale).toBe(true);
    expect(state.error?.code).toBe('CURSOR_STALE');
    expect(state.status).toBe('idle');
    // 筛选条件保留，用户可以立即重查。
    expect(selectedInType(state.selection, 'author')).toEqual(['a1']);

    state = searchReducer(state, { type: 'loadStart', append: false });
    expect(state.cursorStale).toBe(false);
    expect(state.error).toBeNull();
  });

  it('surfaces other errors without discarding already loaded items', () => {
    let state = searchReducer(initialSearchState(), { type: 'page', page: page(['m1'], 'cursor-2'), append: false });
    state = searchReducer(state, { type: 'loadStart', append: true });
    state = searchReducer(state, { type: 'failure', error: { code: 'RATE_LIMITED', message: '太快了' } });
    expect(state.items.map((item) => item.id)).toEqual(['m1']);
    expect(state.error?.code).toBe('RATE_LIMITED');
    expect(state.status).toBe('idle');
  });
});
