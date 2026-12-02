import { useCallback, useEffect, useState, type FormEvent, type ReactNode } from 'react';

import { ApiError, api, type AuditEvent } from '../api/client';
import { Empty, ErrorBanner, Loading, formatTime } from '../components/ui';

export interface AuditPageProps {
  readonly onSessionExpired: () => void;
}

export function AuditPage({ onSessionExpired }: AuditPageProps): ReactNode {
  const [events, setEvents] = useState<readonly AuditEvent[]>([]);
  const [action, setAction] = useState('');
  const [objectType, setObjectType] = useState('');
  const [objectId, setObjectId] = useState('');
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<unknown>(null);
  const [reload, setReload] = useState(0);
  // 续页游标：审计是**最新在前**，超过一页之后更早的 policy.set / source.rename
  // 只能靠它翻出来（否则事后追责断链）。
  const [nextCursor, setNextCursor] = useState<string | null>(null);
  const [loadingMore, setLoadingMore] = useState(false);

  const handleError = useCallback(
    (cause: unknown) => {
      if (cause instanceof ApiError && cause.status === 401) {
        onSessionExpired();
        return;
      }
      setError(cause);
    },
    [onSessionExpired],
  );

  useEffect(() => {
    let cancelled = false;
    setLoading(true);
    setError(null);
    api
      .listAudit(
        {
          ...(action.trim() ? { action: action.trim() } : {}),
          ...(objectType.trim() ? { objectType: objectType.trim() } : {}),
          ...(objectId.trim() ? { objectId: objectId.trim() } : {}),
        },
        null,
        100,
      )
      .then((page) => {
        if (cancelled) {
          return;
        }
        setEvents(page.items);
        setNextCursor(page.nextCursor);
      })
      .catch((cause: unknown) => {
        if (!cancelled) handleError(cause);
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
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
      .listAudit(
        {
          ...(action.trim() ? { action: action.trim() } : {}),
          ...(objectType.trim() ? { objectType: objectType.trim() } : {}),
          ...(objectId.trim() ? { objectId: objectId.trim() } : {}),
        },
        nextCursor,
        100,
      )
      .then((page) => {
        // 追加：审计是"往下翻历史"，替换会把当前正在看的这一段弄丢。
        setEvents((current) => [...current, ...page.items]);
        setNextCursor(page.nextCursor);
      })
      .catch(handleError)
      .finally(() => setLoadingMore(false));
  };

  const applyFilters = (event: FormEvent<HTMLFormElement>): void => {
    event.preventDefault();
    setReload((value) => value + 1);
  };

  return (
    <div className="page audit-page">
      <header className="page-header">
        <h1>审计</h1>
        <button type="button" onClick={() => setReload((value) => value + 1)}>
          刷新
        </button>
      </header>
      <p className="muted small">
        审计内容由服务端裁剪：不含令牌、完整本机路径、资产正文或敏感预览。
      </p>

      <form className="search-bar panel" onSubmit={applyFilters}>
        <label>
          动作
          <input value={action} onChange={(event) => setAction(event.target.value)} placeholder="如 policy.update" />
        </label>
        <label>
          对象类型
          <input value={objectType} onChange={(event) => setObjectType(event.target.value)} placeholder="如 model" />
        </label>
        <label>
          对象 ID
          <input value={objectId} onChange={(event) => setObjectId(event.target.value)} />
        </label>
        <button type="submit">筛选</button>
      </form>

      {error ? <ErrorBanner error={error} onRetry={() => setReload((value) => value + 1)} /> : null}
      {loading ? <Loading /> : null}
      {!loading && events.length === 0 && !error ? <Empty label="没有审计事件。" /> : null}

      {events.length > 0 ? (
        <div className="table-wrap">
          <table className="audit-table">
            <thead>
              <tr>
                <th>时间</th>
                <th>动作</th>
                <th>对象</th>
                <th>操作者</th>
                <th>详情</th>
              </tr>
            </thead>
            <tbody>
              {events.map((event) => (
                <tr key={event.id}>
                  <td>{formatTime(event.at)}</td>
                  <td>
                    <code>{event.action}</code>
                  </td>
                  <td>
                    {event.objectType} <code>{event.objectId}</code>
                  </td>
                  <td>{event.actorUserId ?? '—'}</td>
                  <td>{event.detail ?? '—'}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : null}

      <div className="pager">
        {nextCursor !== null ? (
          <button type="button" onClick={loadMore} disabled={loadingMore}>
            {loadingMore ? '加载中…' : `加载更早的审计（已加载 ${events.length} 条）`}
          </button>
        ) : events.length > 0 ? (
          <span className="muted small">已加载全部 {events.length} 条</span>
        ) : null}
      </div>
    </div>
  );
}
