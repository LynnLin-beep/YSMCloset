import { useEffect, useState, type ReactNode } from 'react';

import { ApiError, api, type ModelDetail } from '../api/client';
import { CapabilityBadges, Diagnostics, ErrorBanner, Loading, StateBadge, TagChips, formatTime } from '../components/ui';
import { ModelViewer } from '../viewer/ModelViewer';

export interface DetailPageProps {
  readonly modelId: string;
  readonly onBack: () => void;
  readonly onSessionExpired: () => void;
}

export function DetailPage({ modelId, onBack, onSessionExpired }: DetailPageProps): ReactNode {
  const [detail, setDetail] = useState<ModelDetail | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [reload, setReload] = useState(0);

  useEffect(() => {
    const controller = new AbortController();
    setDetail(null);
    setError(null);
    api
      .getModel(modelId, controller.signal)
      .then((next) => setDetail(next))
      .catch((cause: unknown) => {
        if (controller.signal.aborted) {
          return;
        }
        if (cause instanceof ApiError && cause.status === 401) {
          onSessionExpired();
          return;
        }
        setError(cause);
      });
    return () => controller.abort();
  }, [modelId, reload, onSessionExpired]);

  const published = detail?.publishedRevision;
  const previewReason =
    detail?.previewUnavailableReason ??
    published?.diagnostics?.[0]?.code ??
    (detail ? 'PREVIEW_UNAVAILABLE' : '');
  const canPreview =
    detail !== null &&
    published !== undefined &&
    detail.capability.static !== 'unavailable';

  return (
    <div className="page detail-page">
      <button type="button" className="link back" onClick={onBack}>
        ← 返回检索
      </button>

      {error ? <ErrorBanner error={error} onRetry={() => setReload((value) => value + 1)} /> : null}
      {!detail && !error ? <Loading /> : null}

      {detail ? (
        <>
          <header className="detail-header">
            <div>
              <h1>{detail.displayName || '（未命名模型）'}</h1>
              <p className="muted small">
                模型 ID <code>{detail.id}</code> · 版本号 {detail.rowVersion} · 更新于 {formatTime(detail.updatedAt)}
              </p>
            </div>
            <StateBadge state={detail.state} />
          </header>

          <section className="panel">
            <h2>预览能力</h2>
            <CapabilityBadges capability={detail.capability} />
            {Object.values(detail.capability).includes('partial') ? (
              <p className="banner banner-warn small">
                部分能力受限：诊断信息已列出，界面不会把局部失败显示为成功。
              </p>
            ) : null}
            {detail.capability.static === 'unavailable' ? (
              <p className="muted">该模型没有可用的静态预览，只有索引与标签可用。</p>
            ) : null}
          </section>

          <section className="panel">
            <h2>3D 预览</h2>
            {canPreview && published ? (
              <ModelViewer modelId={detail.id} revisionId={published.id} channel="library" />
            ) : (
              <div className="viewer-fallback">
                <strong>预览不可用</strong>
                <p className="muted">原因：{previewReason || 'PREVIEW_UNAVAILABLE'}</p>
                <p className="muted small">检索、标签与诊断仍然可用。</p>
              </div>
            )}
          </section>

          <section className="panel">
            <h2>标签</h2>
            <TagChips tags={detail.tags} />
          </section>

          <section className="panel">
            <h2>来源与格式</h2>
            <dl className="meta-grid">
              <div>
                <dt>格式家族</dt>
                <dd>{detail.formatFamily ?? published?.formatFamily ?? '未知'}</dd>
              </div>
              <div>
                <dt>格式版本</dt>
                <dd>{detail.formatVersion ?? published?.formatVersion ?? '未知'}</dd>
              </div>
              <div>
                <dt>版本分桶</dt>
                <dd>{published?.versionBucket ?? '—'}</dd>
              </div>
              <div>
                <dt>来源状态</dt>
                <dd>{detail.sourceStatus}</dd>
              </div>
              <div>
                <dt>来源 ID</dt>
                <dd>
                  <code>{detail.sourceId}</code>
                </dd>
              </div>
              <div>
                <dt>已发布版本</dt>
                <dd>{published ? `${published.id} · 代次 ${published.generation}` : '无'}</dd>
              </div>
              <div>
                <dt>候选版本</dt>
                <dd>
                  {detail.candidateRevision
                    ? `${detail.candidateRevision.id} · 代次 ${detail.candidateRevision.generation}`
                    : '无'}
                </dd>
              </div>
            </dl>
          </section>

          <section className="panel">
            <h2>诊断</h2>
            <Diagnostics diagnostics={detail.diagnostics} />
            {published ? (
              <>
                <h3>已发布版本诊断</h3>
                <Diagnostics diagnostics={published.diagnostics} />
              </>
            ) : null}
            {detail.candidateRevision ? (
              <>
                <h3>候选版本诊断</h3>
                <Diagnostics diagnostics={detail.candidateRevision.diagnostics} />
              </>
            ) : null}
            {!detail.diagnostics?.length && !published?.diagnostics?.length && !detail.candidateRevision?.diagnostics?.length ? (
              <p className="muted">没有诊断信息。</p>
            ) : null}
          </section>
        </>
      ) : null}
    </div>
  );
}
