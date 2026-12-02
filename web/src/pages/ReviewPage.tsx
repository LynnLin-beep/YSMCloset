import { useCallback, useEffect, useState, type ReactNode } from 'react';

import { ApiError, api, reviewETag, type ReviewQueueItem, type Tag } from '../api/client';
import {
  CapabilityBadges,
  Diagnostics,
  Empty,
  ErrorBanner,
  Loading,
  StateBadge,
  formatTime,
} from '../components/ui';
import { ModelViewer } from '../viewer/ModelViewer';

// 单页条数：与服务端上限（100）分开，取 20 是为了让"最早优先"的条目更快出现。
const REVIEW_PAGE_SIZE = 20;

export interface ReviewPageProps {
  readonly onSessionExpired: () => void;
}

export function ReviewPage({ onSessionExpired }: ReviewPageProps): ReactNode {
  const [items, setItems] = useState<readonly ReviewQueueItem[]>([]);
  // 续页游标：队列按"最新优先"排序，积压超过一页时最早的待审条目只能靠它翻出来。
  const [nextCursor, setNextCursor] = useState<string | null>(null);
  const [loadingMore, setLoadingMore] = useState(false);
  const [ratingTags, setRatingTags] = useState<readonly Tag[]>([]);
  const [error, setError] = useState<unknown>(null);
  const [loading, setLoading] = useState(true);
  const [reload, setReload] = useState(0);
  const [openRevision, setOpenRevision] = useState<string | null>(null);
  const [previewRevision, setPreviewRevision] = useState<string | null>(null);
  const [approve, setApprove] = useState(false);
  const [reason, setReason] = useState('');
  const [ratingTagId, setRatingTagId] = useState('');
  const [decisionError, setDecisionError] = useState<string | null>(null);
  const [submitting, setSubmitting] = useState(false);
  const [notice, setNotice] = useState<string | null>(null);

  const handleError = useCallback(
    (cause: unknown) => {
      if (cause instanceof ApiError && cause.status === 401) {
        onSessionExpired();
        return true;
      }
      setError(cause);
      return false;
    },
    [onSessionExpired],
  );

  useEffect(() => {
    let cancelled = false;
    setLoading(true);
    setError(null);
    setNextCursor(null);
    api
      .listReviews(null, REVIEW_PAGE_SIZE)
      .then((page) => {
        if (cancelled) {
          return;
        }
        setItems(page.items);
        setNextCursor(page.nextCursor);
      })
      .catch((cause: unknown) => {
        if (!cancelled) handleError(cause);
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    api
      .listTags('rating')
      .then((tags) => {
        if (!cancelled) setRatingTags(tags);
      })
      .catch(() => {
        // 分级词表不可用时仍允许手填标签 ID，最终由服务端校验。
      });
    return () => {
      cancelled = true;
    };
  }, [reload, handleError]);

  const loadMore = (): void => {
    if (nextCursor === null || loadingMore) {
      return;
    }
    setLoadingMore(true);
    setError(null);
    api
      .listReviews(nextCursor, REVIEW_PAGE_SIZE)
      .then((page) => {
        // 追加而不是替换：已加载的条目要保持可见（审核是逐条进行的）。
        setItems((current) => [...current, ...page.items]);
        setNextCursor(page.nextCursor);
      })
      .catch(handleError)
      .finally(() => setLoadingMore(false));
  };

  const openItem = (item: ReviewQueueItem): void => {
    setOpenRevision(item.revisionId);
    setPreviewRevision(null);
    setApprove(false);
    setReason('');
    setRatingTagId('');
    setDecisionError(null);
    setNotice(null);
  };

  const submit = async (item: ReviewQueueItem): Promise<void> => {
    if (item.version === undefined) {
      setDecisionError('审核条目缺少版本号（服务端若未输出 version），请刷新队列后重试。');
      return;
    }
    if (approve && ratingTagId.trim().length === 0) {
      setDecisionError('批准必须指定年龄分级标签。');
      return;
    }
    setSubmitting(true);
    setDecisionError(null);
    setNotice(null);
    try {
      const updated = await api.decideReview(
        item.revisionId,
        {
          approve,
          ...(reason.trim().length > 0 ? { reason: reason.trim() } : {}),
          ...(approve ? { ratingTagId: ratingTagId.trim() } : {}),
        },
        reviewETag(item.revisionId, item.version),
      );
      setItems((current) => current.map((entry) => (entry.revisionId === updated.revisionId ? updated : entry)));
      setOpenRevision(null);
      setNotice(`已提交审核结论：${updated.state}`);
    } catch (cause) {
      if (cause instanceof ApiError && cause.status === 412) {
        setDecisionError('审核版本已被他人处理，请刷新队列后重试。');
      } else if (cause instanceof ApiError && cause.status === 403) {
        setDecisionError('当前账户没有审核权限。');
      } else if (cause instanceof ApiError && cause.status === 404) {
        setDecisionError('审核条目不存在或当前账户不可见。');
      } else if (!handleError(cause)) {
        setDecisionError('提交失败，请重试。');
      }
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div className="page review-page">
      <header className="page-header">
        <h1>审核队列</h1>
        <button type="button" onClick={() => setReload((value) => value + 1)}>
          刷新
        </button>
      </header>
      <p className="muted small">
        管理员看到了队列元数据；若模型带受限标签且当前账户缺少相应组，条目会被服务端脱敏，这里只显示不透明版本 ID 与状态。
      </p>

      {notice ? <p className="banner banner-ok">{notice}</p> : null}
      {error ? <ErrorBanner error={error} onRetry={() => setReload((value) => value + 1)} /> : null}
      {loading ? <Loading /> : null}
      {!loading && items.length === 0 && !error ? <Empty label="没有待审条目。" /> : null}

      <ul className="review-list">
        {items.map((item) => (
          <li key={item.revisionId} className={`review-card${item.redacted ? ' is-redacted' : ''}`}>
            <div className="review-head">
              <div>
                <h2>
                  {item.redacted ? '已脱敏条目' : item.displayName || '（未命名模型）'}
                </h2>
                <p className="muted small">
                  版本 ID <code>{item.revisionId}</code>
                  {/* 脱敏条目只展示不透明版本 ID 与状态，不暴露提交时间等元数据。 */}
                  {item.redacted ? null : (
                    <>
                      {' '}
                      · 版本 {item.version ?? '—'} · 提交于 {formatTime(item.submittedAt)}
                    </>
                  )}
                </p>
              </div>
              <StateBadge state={item.state} />
            </div>

            {item.redacted ? (
              <p className="banner banner-warn small" role="status">
                内容已脱敏：当前账户没有读取该模型内容的权限，只能看到不透明版本 ID 与状态。
              </p>
            ) : (
              <>
                <CapabilityBadges capability={item.capability} />
                {item.formatFamily ? <p className="muted small">格式：{item.formatFamily}</p> : null}
                <Diagnostics diagnostics={item.diagnostics} />
                <div className="control-row">
                  <button type="button" onClick={() => setPreviewRevision(item.revisionId)}>
                    查看预览
                  </button>
                  <button type="button" onClick={() => openItem(item)}>
                    处理审核
                  </button>
                </div>
                {previewRevision === item.revisionId ? (
                  <ModelViewer modelId={item.modelId} revisionId={item.revisionId} channel="review" />
                ) : null}
              </>
            )}

            {openRevision === item.revisionId && !item.redacted ? (
              <form
                className="review-form"
                onSubmit={(event) => {
                  event.preventDefault();
                  void submit(item);
                }}
              >
                <label className="inline">
                  <input type="checkbox" checked={approve} onChange={(event) => setApprove(event.target.checked)} />
                  批准（不勾选表示拒绝）
                </label>
                {approve ? (
                  <label>
                    年龄分级
                    {ratingTags.length > 0 ? (
                      <select value={ratingTagId} onChange={(event) => setRatingTagId(event.target.value)} required>
                        <option value="">请选择</option>
                        {ratingTags.map((tag) => (
                          <option key={tag.id} value={tag.id}>
                            {tag.name}
                          </option>
                        ))}
                      </select>
                    ) : (
                      <input
                        value={ratingTagId}
                        onChange={(event) => setRatingTagId(event.target.value)}
                        placeholder="年龄分级标签 ID"
                        required
                      />
                    )}
                  </label>
                ) : null}
                <label>
                  理由（可选）
                  <textarea
                    value={reason}
                    onChange={(event) => setReason(event.target.value)}
                    maxLength={1000}
                    rows={2}
                  />
                </label>
                {decisionError ? (
                  <p className="banner banner-error" role="alert">
                    {decisionError}
                  </p>
                ) : null}
                <div className="control-row">
                  <button type="submit" disabled={submitting}>
                    {submitting ? '提交中…' : '提交结论'}
                  </button>
                  <button type="button" onClick={() => setOpenRevision(null)}>
                    取消
                  </button>
                </div>
              </form>
            ) : null}
          </li>
        ))}
      </ul>

      <div className="pager">
        {nextCursor !== null ? (
          <button type="button" onClick={loadMore} disabled={loadingMore}>
            {loadingMore ? '加载中…' : `加载更早的待审条目（已加载 ${items.length} 条）`}
          </button>
        ) : items.length > 0 ? (
          <span className="muted small">已加载全部 {items.length} 条待审条目</span>
        ) : null}
      </div>
    </div>
  );
}
