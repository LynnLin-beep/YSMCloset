/**
 * 检索分面与游标分页的纯状态机。
 *
 * 语义（设计稿 §4.1）：
 * - 同一分面类型内多选为 OR（`author=a&author=b`）。
 * - 不同类型之间为 AND（服务端按类型各自过滤后取交集）。
 * - 前端不复制权限规则：可见集合、分面计数、游标合法性全部由服务端判定。
 * - 筛选条件或关键词变化后旧游标失效，必须清空已加载页并从第一页重查。
 */

import type { components } from '../../api/schema';

export const TAG_TYPES = ['author', 'work', 'character', 'rating', 'custom'] as const;
export type TagType = (typeof TAG_TYPES)[number];

export type FacetSelection = Readonly<Record<TagType, readonly string[]>>;

export const EMPTY_SELECTION: FacetSelection = Object.freeze({
  author: Object.freeze([]) as readonly string[],
  work: Object.freeze([]) as readonly string[],
  character: Object.freeze([]) as readonly string[],
  rating: Object.freeze([]) as readonly string[],
  custom: Object.freeze([]) as readonly string[],
});

type ModelSummary = components['schemas']['ModelSummary'];
type Facets = components['schemas']['Facets'];
type SearchPage = components['schemas']['SearchPage'];

export function selectedInType(selection: FacetSelection, type: TagType): readonly string[] {
  return selection[type];
}

export function isFacetSelected(selection: FacetSelection, type: TagType, tagId: string): boolean {
  return selection[type].includes(tagId);
}

/** 同一类型内切换一个标签：已选则移除，未选则追加（OR）。 */
export function toggleFacet(selection: FacetSelection, type: TagType, tagId: string): FacetSelection {
  const current = selection[type];
  const next = current.includes(tagId)
    ? current.filter((value) => value !== tagId)
    : [...current, tagId];
  return { ...selection, [type]: next };
}

export function clearFacetType(selection: FacetSelection, type: TagType): FacetSelection {
  return { ...selection, [type]: [] };
}

export function selectionCount(selection: FacetSelection): number {
  return TAG_TYPES.reduce((total, type) => total + selection[type].length, 0);
}

/** 分面类型到 REST 查询参数的映射（自定义标签在契约里叫 `tag`）。 */
export const FACET_PARAM_NAMES: Readonly<Record<TagType, string>> = {
  author: 'author',
  work: 'work',
  character: 'character',
  rating: 'rating',
  custom: 'tag',
};

/** 稳定顺序的查询参数对：类型按 author/work/character/rating/custom，类型内保留点击顺序。 */
export function facetParamPairs(selection: FacetSelection): Array<[string, string]> {
  const pairs: Array<[string, string]> = [];
  for (const type of TAG_TYPES) {
    for (const tagId of selection[type]) {
      pairs.push([FACET_PARAM_NAMES[type], tagId]);
    }
  }
  return pairs;
}

export interface SearchParamsInput {
  readonly q: string;
  readonly selection: FacetSelection;
  readonly cursor?: string | null;
  readonly limit?: number;
}

export function buildSearchParams(input: SearchParamsInput): URLSearchParams {
  const params = new URLSearchParams();
  const keyword = input.q.trim();
  if (keyword.length > 0) {
    params.set('q', keyword);
  }
  for (const [type, tagId] of facetParamPairs(input.selection)) {
    params.append(type, tagId);
  }
  if (input.cursor) {
    params.set('cursor', input.cursor);
  }
  if (input.limit !== undefined) {
    params.set('limit', String(input.limit));
  }
  return params;
}

export type SearchStatus = 'idle' | 'loading' | 'loadingMore';

export interface SearchError {
  readonly code: string;
  readonly message: string;
}

export interface SearchState {
  readonly q: string;
  readonly selection: FacetSelection;
  readonly items: readonly ModelSummary[];
  readonly facets: Facets | null;
  readonly nextCursor: string | null;
  readonly policyEpoch: number | null;
  readonly totalEstimate: number | null;
  readonly status: SearchStatus;
  readonly error: SearchError | null;
  readonly cursorStale: boolean;
}

export function initialSearchState(): SearchState {
  return {
    q: '',
    selection: EMPTY_SELECTION,
    items: [],
    facets: null,
    nextCursor: null,
    policyEpoch: null,
    totalEstimate: null,
    status: 'idle',
    error: null,
    cursorStale: false,
  };
}

export type SearchAction =
  | { readonly type: 'setQuery'; readonly q: string }
  | { readonly type: 'toggle'; readonly tagType: TagType; readonly tagId: string }
  | { readonly type: 'clearType'; readonly tagType: TagType }
  | { readonly type: 'clearAll' }
  | { readonly type: 'loadStart'; readonly append: boolean }
  | { readonly type: 'page'; readonly page: SearchPage; readonly append: boolean }
  | { readonly type: 'failure'; readonly error: SearchError }
  | { readonly type: 'reset' };

const RESET_RESULTS = {
  items: [] as readonly ModelSummary[],
  facets: null,
  nextCursor: null,
  policyEpoch: null,
  totalEstimate: null,
  status: 'idle' as const,
  error: null,
  cursorStale: false,
};

function mergeById(existing: readonly ModelSummary[], incoming: readonly ModelSummary[]): ModelSummary[] {
  const seen = new Set(existing.map((item) => item.id));
  const merged = [...existing];
  for (const item of incoming) {
    if (!seen.has(item.id)) {
      seen.add(item.id);
      merged.push(item);
    }
  }
  return merged;
}

export function searchReducer(state: SearchState, action: SearchAction): SearchState {
  switch (action.type) {
    case 'setQuery':
      return { ...state, ...RESET_RESULTS, q: action.q };
    case 'toggle':
      return {
        ...state,
        ...RESET_RESULTS,
        selection: toggleFacet(state.selection, action.tagType, action.tagId),
      };
    case 'clearType':
      return { ...state, ...RESET_RESULTS, selection: clearFacetType(state.selection, action.tagType) };
    case 'clearAll':
      return { ...state, ...RESET_RESULTS, selection: EMPTY_SELECTION };
    case 'loadStart':
      if (action.append) {
        return { ...state, status: 'loadingMore', error: null };
      }
      return { ...state, status: 'loading', error: null, cursorStale: false };
    case 'page':
      return {
        ...state,
        items: action.append ? mergeById(state.items, action.page.items) : [...action.page.items],
        facets: action.page.facets,
        nextCursor: action.page.nextCursor ?? null,
        policyEpoch: action.page.policyEpoch,
        totalEstimate: action.page.totalEstimate ?? null,
        status: 'idle',
        error: null,
        cursorStale: false,
      };
    case 'failure':
      if (action.error.code === 'CURSOR_STALE') {
        // 游标绑定筛选条件、用户与代次；失效时清空续页状态并提示重查，保留筛选条件。
        return {
          ...state,
          items: [],
          facets: null,
          nextCursor: null,
          totalEstimate: null,
          status: 'idle',
          error: action.error,
          cursorStale: true,
        };
      }
      return { ...state, status: 'idle', error: action.error };
    case 'reset':
      return initialSearchState();
    default:
      return state;
  }
}
