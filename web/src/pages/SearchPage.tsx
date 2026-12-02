import { useCallback, useEffect, useReducer, useRef, useState, type FormEvent, type ReactNode } from 'react';

import { ApiError, api, isApiError } from '../api/client';
import { CapabilityBadges, Empty, ErrorBanner, Loading, TagChips, formatTime } from '../components/ui';
import { BulkTagBar } from '../features/search/BulkTagBar';
import { toggleAllVisible, toggleSelection } from '../features/search/selection';
import { versionCountLabel } from '../features/detail/versions';
import {
  TAG_TYPES,
  initialSearchState,
  searchReducer,
  selectedInType,
  selectionCount,
  type FacetSelection,
  type TagType,
} from '../features/search/facets';

const PAGE_SIZE = 24;

const FACET_LABELS: Record<TagType, string> = {
  author: '作者',
  work: '作品',
  character: '角色',
  rating: '年龄分级',
  custom: '自定义标签',
};

export interface SearchPageProps {
  readonly onOpenModel: (modelId: string) => void;
  readonly onSessionExpired: () => void;
  /**
   * 上报本次响应的策略代次（规范 §4.2：代次变化时释放已加载资产）。
   *
   * 为什么由检索页上报：它是唯一每个请求都带回 `policyEpoch` 的读路径（详情响应没有）。
   * App 拿它和账户建立时的代次比，就能发现"我看到的可见集合已经过期"。
   */
  readonly onPolicyEpoch?: (epoch: number) => void;
}

function toSearchError(error: unknown): { code: string; message: string } {
  if (isApiError(error)) {
    return { code: error.code, message: error.message };
  }
  if (error instanceof Error) {
    return { code: 'NETWORK', message: error.message };
  }
  return { code: 'UNKNOWN', message: '未知错误' };
}

export function SearchPage({ onOpenModel, onSessionExpired, onPolicyEpoch }: SearchPageProps): ReactNode {
  const [state, dispatch] = useReducer(searchReducer, undefined, initialSearchState);
  const [keyword, setKeyword] = useState('');
  const [reloadNonce, setReloadNonce] = useState(0);
  // 批量打标的选择：模型 ID → **选中那一刻**的 rowVersion（提交时原样回传）。
  // 名字带 bulk 前缀：本文件里 `selected` 已经是"分面选择"，两者不能混。
  const [bulkSelected, setBulkSelected] = useState<ReadonlyMap<string, number>>(() => new Map());
  const [bulkNotice, setBulkNotice] = useState<string | null>(null);
  const [showBulk, setShowBulk] = useState(false);
  const requestSeq = useRef(0);
  const filterKey = JSON.stringify([state.q, state.selection]);

  const handleFailure = useCallback(
    (error: unknown) => {
      const failure = toSearchError(error);
      if (failure.code === 'HTTP_401' || (error instanceof ApiError && error.status === 401)) {
        onSessionExpired();
        return;
      }
      dispatch({ type: 'failure', error: failure });
    },
    [onSessionExpired],
  );

  useEffect(() => {
    const seq = requestSeq.current + 1;
    requestSeq.current = seq;
    const controller = new AbortController();
    // 过滤条件变了：已选中的行可能根本不在新结果里，留着会让"应用到选中"改到看不见的行。
    setBulkSelected(new Map());
    setBulkNotice(null);
    dispatch({ type: 'loadStart', append: false });
    api
      .search({ q: state.q, selection: state.selection, limit: PAGE_SIZE, signal: controller.signal })
      .then((page) => {
        if (requestSeq.current === seq) {
          dispatch({ type: 'page', page, append: false });
          onPolicyEpoch?.(page.policyEpoch);
        }
      })
      .catch((error: unknown) => {
        if (controller.signal.aborted || requestSeq.current !== seq) {
          return;
        }
        handleFailure(error);
      });
    return () => controller.abort();
    // filterKey 覆盖关键词与分面；reloadNonce 用于游标失效后重查；
    // onPolicyEpoch 必须由调用方用 useCallback 固定（否则每次渲染都会重查）。
  }, [filterKey, reloadNonce, handleFailure, onPolicyEpoch]);

  const loadMore = (): void => {
    if (!state.nextCursor || state.status !== 'idle') {
      return;
    }
    const seq = requestSeq.current + 1;
    requestSeq.current = seq;
    dispatch({ type: 'loadStart', append: true });
    api
      .search({
        q: state.q,
        selection: state.selection,
        cursor: state.nextCursor,
        limit: PAGE_SIZE,
      })
      .then((page) => {
        if (requestSeq.current === seq) {
          dispatch({ type: 'page', page, append: true });
        }
      })
      .catch((error: unknown) => {
        if (requestSeq.current === seq) {
          handleFailure(error);
        }
      });
  };

  const onSearch = (event: FormEvent<HTMLFormElement>): void => {
    event.preventDefault();
    if (keyword.trim() === state.q) {
      setReloadNonce((value) => value + 1);
    } else {
      dispatch({ type: 'setQuery', q: keyword });
    }
  };

  const toggle = (type: TagType, tagId: string): void => {
    dispatch({ type: 'toggle', tagType: type, tagId });
  };

  const removeSelected = (type: TagType, tagId: string): void => {
    dispatch({ type: 'toggle', tagType: type, tagId });
  };

  const selected: FacetSelection = state.selection;
  const activeSelectionCount = selectionCount(selected);
  const facetName = (type: TagType, tagId: string): string =>
    state.facets?.[type].find((count) => count.tagId === tagId)?.name ?? tagId;

  return (
    <div className="page search-page">
      <section className="panel">
        <form className="search-bar" onSubmit={onSearch} role="search">
          <label className="grow">
            关键词
            <input
              value={keyword}
              onChange={(event) => setKeyword(event.target.value)}
              placeholder="名称、作者、作品…"
              maxLength={200}
            />
          </label>
          <button type="submit">检索</button>
          <button
            type="button"
            onClick={() => {
              setKeyword('');
              dispatch({ type: 'reset' });
            }}
            disabled={state.q.length === 0 && activeSelectionCount === 0}
          >
            清空
          </button>
        </form>
        <p className="muted small">
          已由服务端按当前账户可见集合过滤；分面计数与联想不会泄露不可见模型。
        </p>
      </section>

      {state.cursorStale ? (
        <div className="banner banner-warn" role="alert">
          <span>结果游标已失效（筛选条件、账户或权限代次已变化），已重置结果。</span>
          <button type="button" className="link" onClick={() => setReloadNonce((value) => value + 1)}>
            重新检索
          </button>
        </div>
      ) : null}

      {state.error && !state.cursorStale ? (
        <ErrorBanner error={state.error} onRetry={() => setReloadNonce((value) => value + 1)} />
      ) : null}

      {activeSelectionCount > 0 ? (
        <ul className="chips selected-chips" aria-label="已选筛选">
          {TAG_TYPES.flatMap((type) =>
            selectedInType(selected, type).map((tagId) => (
              <li key={`${type}-${tagId}`} className="chip">
                <span className="chip-type">{FACET_LABELS[type]}</span>
                <span className="chip-name">{facetName(type, tagId)}</span>
                <button
                  type="button"
                  className="chip-remove"
                  aria-label={`移除 ${FACET_LABELS[type]} ${tagId}`}
                  onClick={() => removeSelected(type, tagId)}
                >
                  ×
                </button>
              </li>
            )),
          )}
        </ul>
      ) : null}

      <div className="search-layout">
        <aside className="facets" aria-label="分面筛选">
          {TAG_TYPES.map((type) => {
            const counts = state.facets?.[type] ?? [];
            return (
              <section key={type} className="facet">
                <header>
                  <h2>{FACET_LABELS[type]}</h2>
                  {selectedInType(selected, type).length > 0 ? (
                    <button
                      type="button"
                      className="link"
                      onClick={() => dispatch({ type: 'clearType', tagType: type })}
                    >
                      清除
                    </button>
                  ) : null}
                </header>
                {counts.length === 0 ? (
                  <p className="muted small">无可用标签</p>
                ) : (
                  <ul>
                    {counts.map((count) => (
                      <li key={count.tagId}>
                        <label>
                          <input
                            type="checkbox"
                            checked={selectedInType(selected, type).includes(count.tagId)}
                            onChange={() => toggle(type, count.tagId)}
                          />
                          <span className="facet-name">{count.name}</span>
                          <span className="facet-count">{count.count}</span>
                        </label>
                      </li>
                    ))}
                  </ul>
                )}
              </section>
            );
          })}
        </aside>

        <section className="results" aria-live="polite">
          <header className="results-header">
            <h2>检索结果</h2>
            <span className="muted">
              {state.status === 'loading'
                ? '加载中…'
                : `${state.items.length} 个已加载${state.totalEstimate !== null ? ` / 约 ${state.totalEstimate} 个` : ''}`}
            </span>
            {state.items.length > 0 ? (
              <label className="inline">
                <input
                  type="checkbox"
                  checked={state.items.length > 0 && state.items.every((item) => bulkSelected.has(item.id))}
                  onChange={() =>
                    setBulkSelected((current) =>
                      toggleAllVisible(
                        current,
                        state.items.map((item) => ({ id: item.id, rowVersion: item.rowVersion })),
                      ),
                    )
                  }
                />
                全选本页
              </label>
            ) : null}
            <button type="button" className="link" onClick={() => setShowBulk((value) => !value)}>
              {showBulk ? '收起批量打标' : '批量打标…'}
            </button>
          </header>

          {bulkNotice ? (
            <p className="banner banner-ok" role="status">
              {bulkNotice}
            </p>
          ) : null}

          {showBulk ? (
            <BulkTagBar
              selected={bulkSelected}
              onApplied={(updated) => {
                setBulkNotice(`已更新 ${updated} 个模型（列表已刷新）。`);
                setBulkSelected(new Map());
                setReloadNonce((value) => value + 1);
              }}
              onClear={() => setBulkSelected(new Map())}
              onSessionExpired={onSessionExpired}
              onConflict={() => {
                setBulkSelected(new Map());
                setReloadNonce((value) => value + 1);
              }}
            />
          ) : null}

          {state.status === 'loading' && state.items.length === 0 ? <Loading /> : null}
          {state.status !== 'loading' && state.items.length === 0 && !state.error ? (
            <Empty label="没有符合条件且当前账户可见的模型。" />
          ) : null}

          <ul className="model-list">
            {state.items.map((model) => {
              // 一行代表一个模型（按组收敛），版本数 > 1 才提"共 N 个版本"。
              const versionBadge = versionCountLabel(model.versionCount);
              const notes = model.notes?.trim() ?? '';
              return (
                <li key={model.id} className="model-row">
                  {/* 复选框必须在卡片按钮**外面**：按钮里嵌 input 既不合规也点不到。 */}
                  <input
                    type="checkbox"
                    className="model-select"
                    aria-label={`选择 ${model.displayName || model.id}`}
                    checked={bulkSelected.has(model.id)}
                    onChange={() => {
                      setBulkNotice(null);
                      setBulkSelected((current) => toggleSelection(current, model.id, model.rowVersion));
                    }}
                  />
                  <button type="button" className="model-card" onClick={() => onOpenModel(model.id)}>
                    <div className="model-card-head">
                      <h3>{model.displayName || '（未命名模型）'}</h3>
                      <span className="model-card-tags-inline">
                        {versionBadge ? <span className="badge badge-version">{versionBadge}</span> : null}
                        <span className={`state state-${model.state}`}>{model.state}</span>
                      </span>
                    </div>
                    <CapabilityBadges capability={model.capability} />
                    {notes ? (
                      // 视觉上一行截断，全文放 title：备注是作者手写的短文本，展开按钮不值当。
                      <p className="model-card-notes muted small" title={model.notes}>
                        {notes}
                      </p>
                    ) : null}
                    <TagChips tags={model.tags} />
                    <div className="model-card-foot">
                      <span className="muted small">更新于 {formatTime(model.updatedAt)}</span>
                      {model.previewUnavailableReason ? (
                        <span className="muted small">预览：{model.previewUnavailableReason}</span>
                      ) : null}
                    </div>
                  </button>
                </li>
              );
            })}
          </ul>

          <div className="pager">
            {state.nextCursor ? (
              <button type="button" onClick={loadMore} disabled={state.status !== 'idle'}>
                {state.status === 'loadingMore' ? '加载中…' : '加载更多'}
              </button>
            ) : state.items.length > 0 ? (
              <span className="muted">已到最后一页</span>
            ) : null}
          </div>
        </section>
      </div>
    </div>
  );
}
