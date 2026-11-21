import { useEffect, useMemo, useRef, useState, type FormEvent, type ReactNode } from 'react';

import { ApiError, api, modelETag, type ModelDetail } from '../api/client';
import {
  CapabilityBadges,
  Diagnostics,
  ErrorBanner,
  Loading,
  StateBadge,
  TagChips,
  describeError,
  formatTime,
} from '../components/ui';
import {
  canEditNotes,
  downloadState,
  notesFieldError,
  orderVersions,
  pickDefaultVersion,
} from '../features/detail/versions';
import { ModelViewer } from '../viewer/ModelViewer';

export interface DetailPageProps {
  readonly modelId: string;
  /** 当前账户角色（来自 `GET /me`）。只用来决定是否显示备注编辑框，不是安全边界。 */
  readonly role: string;
  /** 切换版本：把路由换成该版本的 modelId，由既有加载逻辑重取详情与预览。 */
  readonly onSelectVersion: (modelId: string) => void;
  readonly onBack: () => void;
  readonly onSessionExpired: () => void;
}

/** 备注长度上限：与 OpenAPI 的 `maxLength: 1000` 一致，避免必然失败的提交。 */
const NOTES_MAX_LENGTH = 1000;

export function DetailPage({ modelId, role, onSelectVersion, onBack, onSessionExpired }: DetailPageProps): ReactNode {
  const [detail, setDetail] = useState<ModelDetail | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [reload, setReload] = useState(0);

  // 备注编辑：草稿与服务端值分开存，保存成功才用响应回填（服务端可能裁剪/规整文本）。
  const [notesDraft, setNotesDraft] = useState('');
  const [notesError, setNotesError] = useState<string | null>(null);
  const [notesNotice, setNotesNotice] = useState<string | null>(null);
  const [notesSaving, setNotesSaving] = useState(false);

  // 下载开关只有发起请求才会知道（服务端不给能力字段）；先把按钮当可用渲染，
  // 收到 403 DOWNLOAD_DISABLED 后翻成 false，按钮随之隐藏。
  const [downloadEnabled, setDownloadEnabled] = useState(true);
  const [downloadError, setDownloadError] = useState<unknown>(null);
  const [downloading, setDownloading] = useState(false);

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

  // 草稿跟随服务端值：(版本 ID, 备注) 一变就重置。换版本时避免把上一版本的备注写到新版本上；
  // 412 刷新后这里会显示别人刚写的内容——"已刷新"提示的意义就是让用户看到事实，而不是保留旧草稿。
  useEffect(() => {
    setNotesDraft(detail?.notes ?? '');
  }, [detail?.id, detail?.notes]);

  // 只有"真的换了版本"才清提示。不能用 `[detail?.id]` 直接清：412 的处理先 setNotesError 再
  // setReload，重载会把 detail 置回 null（id → undefined），那次"换值"会把刚写下的
  // "已被其他人修改，已刷新"抹掉，用户只会看到一闪而过。加载中（id 为空）一律不动提示。
  const lastVersionId = useRef<string | null>(null);
  useEffect(() => {
    const id = detail?.id ?? null;
    if (id === null || lastVersionId.current === id) {
      return;
    }
    lastVersionId.current = id;
    setNotesError(null);
    setNotesNotice(null);
  }, [detail?.id]);

  const published = detail?.publishedRevision;
  const previewReason =
    detail?.previewUnavailableReason ??
    published?.diagnostics?.[0]?.code ??
    (detail ? 'PREVIEW_UNAVAILABLE' : '');
  const canPreview =
    detail !== null &&
    published !== undefined &&
    detail.capability.static !== 'unavailable';

  const versions = useMemo(() => orderVersions(detail?.versions ?? []), [detail]);
  // 高亮"我正在看的这一版"：优先服务端 isCurrent，其次与路由 modelId 相同，最后回落到默认版本。
  const currentVersion =
    versions.find((item) => item.isCurrent || item.modelId === detail?.id) ?? pickDefaultVersion(versions);

  const downloads = downloadState({ enabled: downloadEnabled, published: detail?.state === 'published' });
  const editable = canEditNotes(role);
  const notesDirty = detail !== null && notesDraft !== (detail.notes ?? '');

  const saveNotes = (event: FormEvent<HTMLFormElement>): void => {
    event.preventDefault();
    if (!detail || notesSaving) {
      return;
    }
    setNotesSaving(true);
    setNotesError(null);
    setNotesNotice(null);
    api
      .patchModel(detail.id, { notes: notesDraft }, modelETag(detail.id, detail.rowVersion))
      .then((next) => {
        setDetail(next);
        setNotesNotice('已保存');
      })
      .catch((cause: unknown) => {
        if (cause instanceof ApiError) {
          if (cause.status === 401) {
            onSessionExpired();
            return;
          }
          if (cause.status === 412) {
            // 乐观并发：别人先写成功了。刷新拿到新的 rowVersion，用户再决定是否重写。
            setNotesError('已被其他人修改，已刷新');
            setReload((value) => value + 1);
            return;
          }
          const fieldError = notesFieldError(cause);
          if (fieldError) {
            setNotesError(fieldError);
            return;
          }
        }
        setNotesError(describeError(cause));
      })
      .finally(() => setNotesSaving(false));
  };

  const startDownload = (): void => {
    if (!detail || downloading) {
      return;
    }
    setDownloading(true);
    setDownloadError(null);
    api
      .downloadPackage(detail.id)
      .then((file) => saveBlob(file.blob, file.filename))
      .catch((cause: unknown) => {
        if (cause instanceof ApiError && cause.status === 401) {
          onSessionExpired();
          return;
        }
        if (cause instanceof ApiError && cause.status === 403 && cause.code === 'DOWNLOAD_DISABLED') {
          // 不是错误而是一种能力开关：把按钮整个收掉，只留一行说明。
          setDownloadEnabled(false);
          return;
        }
        setDownloadError(cause);
      })
      .finally(() => setDownloading(false));
  };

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
                模型 ID <code>{detail.id}</code> · 版本号 {detail.versionLabel || '未标版本'} · 更新于{' '}
                {formatTime(detail.updatedAt)}
              </p>
            </div>
            <StateBadge state={detail.state} />
          </header>

          <div className="detail-actions" aria-live="polite">
            {downloads === 'enabled' ? (
              <button type="button" onClick={startDownload} disabled={downloading}>
                {downloading ? '准备下载…' : '下载源包'}
              </button>
            ) : null}
            {downloads === 'hidden' ? (
              <span className="muted small">本机未开启源包下载（DOWNLOAD_DISABLED）。</span>
            ) : null}
            {downloads === 'disabled' ? (
              <span className="muted small">只有已发布的版本可以下载源包；当前状态：{detail.state}。</span>
            ) : null}
            {downloadError ? <ErrorBanner error={downloadError} /> : null}
          </div>

          {versions.length > 1 ? (
            <section className="panel" aria-labelledby="versions-title">
              <h2 id="versions-title">版本</h2>
              <ul className="version-list">
                {versions.map((item) => {
                  const current = item.modelId === currentVersion?.modelId;
                  return (
                    <li key={item.modelId}>
                      <button
                        type="button"
                        className={`version-item${current ? ' version-item-current' : ''}`}
                        aria-current={current ? 'true' : undefined}
                        disabled={current}
                        onClick={() => onSelectVersion(item.modelId)}
                      >
                        <span className="version-label">{item.versionLabel || '未标版本'}</span>
                        <StateBadge state={item.state} />
                        <span className="version-notes muted small" title={item.notes ?? ''}>
                          {item.notes?.trim() ? item.notes : '无备注'}
                        </span>
                      </button>
                    </li>
                  );
                })}
              </ul>
              <p className="muted small">
                共 {versions.length} 个可见版本。切换版本会重新加载该版本的详情与预览；不可见版本不会出现在这里。
              </p>
            </section>
          ) : null}

          <section className="panel">
            <h2>备注</h2>
            {editable ? (
              <form className="notes-form" onSubmit={saveNotes}>
                <label className="grow">
                  版本备注（典型内容：所需 YSM mod 版本）
                  <textarea
                    value={notesDraft}
                    onChange={(event) => setNotesDraft(event.target.value)}
                    maxLength={NOTES_MAX_LENGTH}
                    rows={3}
                    placeholder="例如：需要 YSM 2.5 及以上"
                  />
                </label>
                <div className="notes-form-actions">
                  <button type="submit" disabled={notesSaving || !notesDirty}>
                    {notesSaving ? '保存中…' : '保存备注'}
                  </button>
                  <span className="muted small">
                    {notesDraft.length}/{NOTES_MAX_LENGTH}
                  </span>
                </div>
                {notesError ? (
                  <p className="field-error" role="alert">
                    {notesError}
                  </p>
                ) : null}
                {notesNotice ? <p className="muted small">{notesNotice}</p> : null}
              </form>
            ) : (
              <p className={detail.notes?.trim() ? 'notes-readonly' : 'muted'}>
                {detail.notes?.trim() ? detail.notes : '这个版本还没有备注。'}
              </p>
            )}
          </section>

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

/**
 * 把已下载的字节交给浏览器保存。
 *
 * 用 object URL + `<a download>` 而不是直接跳转：文件名来自响应的
 * Content-Disposition（已解转义），跳转只能依赖服务端 header，失败时还会把页面带走。
 * object URL 延迟释放——立刻 revoke 在部分浏览器会打断正在进行的下载。
 */
function saveBlob(blob: Blob, filename: string): void {
  const url = URL.createObjectURL(blob);
  const link = document.createElement('a');
  link.href = url;
  link.download = filename;
  link.rel = 'noopener';
  document.body.appendChild(link);
  link.click();
  link.remove();
  window.setTimeout(() => URL.revokeObjectURL(url), 60_000);
}
