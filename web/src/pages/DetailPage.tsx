import { useEffect, useMemo, useRef, useState, type FormEvent, type ReactNode } from 'react';

import { ApiError, api, modelETag, type ModelDetail } from '../api/client';
import {
  CapabilityBadges,
  Diagnostics,
  ErrorBanner,
  Loading,
  StateBadge,
  describeError,
  formatTime,
} from '../components/ui';
import {
  SERVER_NOTES_CHANGED_NOTICE,
  canEditNotes,
  downloadErrorMessage,
  downloadState,
  isCurrentScope,
  mergeSavedDetail,
  notesFieldError,
  orderVersions,
  pickDefaultVersion,
  resolveNotesDraft,
  serverNotesChanged,
  shouldWriteBackSavedDetail,
  type DetailScope,
} from '../features/detail/versions';
import { MetadataEditor } from '../features/detail/MetadataEditor';
import { ModelViewer } from '../viewer/ModelViewer';

export interface DetailPageProps {
  readonly modelId: string;
  /** 当前账户角色（来自 `GET /me`）。只用来决定是否显示备注编辑框，不是安全边界。 */
  readonly role: string;
  /**
   * 当前策略代次（由 App 从检索响应里跟踪）。
   *
   * 变化即意味着"可见集合可能已变"：重新取详情，并**重建 3D 视图**（卸载 = dispose
   * 纹理与几何，规范 §4.2 要求策略代次变化时释放已加载资产）。
   */
  readonly policyEpoch?: number;
  /** 切换版本：把路由换成该版本的 modelId，由既有加载逻辑重取详情与预览。 */
  readonly onSelectVersion: (modelId: string) => void;
  readonly onBack: () => void;
  readonly onSessionExpired: () => void;
}

/** 备注长度上限：与 OpenAPI 的 `maxLength: 1000` 一致，避免必然失败的提交。 */
const NOTES_MAX_LENGTH = 1000;

export function DetailPage({
  modelId,
  role,
  policyEpoch,
  onSelectVersion,
  onBack,
  onSessionExpired,
}: DetailPageProps): ReactNode {
  const [detail, setDetail] = useState<ModelDetail | null>(null);
  const [error, setError] = useState<unknown>(null);
  const [reload, setReload] = useState(0);

  // 备注编辑：草稿与服务端值分开存，保存成功才用响应回填（服务端可能裁剪/规整文本）。
  // 记下"我这次渲染看到的代次"：一旦变了就重取详情并重建 viewer。
  const [epochSeen, setEpochSeen] = useState<number | null>(null);
  const [notesDraft, setNotesDraft] = useState('');
  const [notesError, setNotesError] = useState<string | null>(null);
  const [notesNotice, setNotesNotice] = useState<string | null>(null);
  const [notesSaving, setNotesSaving] = useState(false);

  // 下载开关只有发起请求才会知道（服务端不给能力字段）；先把按钮当可用渲染，
  // 收到 403 DOWNLOAD_DISABLED 后翻成 false，按钮随之隐藏。
  const [downloadEnabled, setDownloadEnabled] = useState(true);
  const [downloadError, setDownloadError] = useState<string | null>(null);
  const [downloading, setDownloading] = useState(false);

  // 备注草稿按 modelId 存：切到别的版本再切回来，写了一半的备注还在（不做确认弹窗）。
  const drafts = useRef(new Map<string, string>());
  // 每个版本"上一次见到的服务端备注"。用来发现"别人改了备注，而界面被本地草稿遮住"——
  // 有草稿时界面恒显示草稿，用户看不到服务端已经变了，必须由这里提醒一句。
  const seenServerNotes = useRef(new Map<string, string>());
  // 当前作用域（版本 + 来源根）。所有异步响应写回 state 之前都先过 isCurrentScope：
  // 保存、下载、错误提示、在途标记共用同一个判定，避免"某条路径忘了判"再逃逸一次。
  const scope = useRef<DetailScope | null>(null);

  // 路由一旦换成别的版本，就是新作用域。sourceId 先置 null：这表示"这个版本的详情还没
  // 落地"，这段时间里旧版本的任何响应都不算当前——宁可丢一次响应，也不写错版本。
  useEffect(() => {
    scope.current = { modelId, sourceId: null };
  }, [modelId]);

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

  // 只有"真的换了版本"才清提示。不能直接用 `[detail?.id]` 清：412 的处理先 setNotesError 再
  // setReload，重载会把 detail 置回 null（id → undefined），那次"换值"会把刚写下的
  // "已被其他人修改，已刷新"抹掉，用户只会看到一闪而过。加载中（id 为空）一律不动提示。
  const lastVersionId = useRef<string | null>(null);

  // 草稿按 modelId 取：有本地草稿就用它（切走再切回不丢），否则显示服务端值。换版本时不会把
  // 上一版本的备注写到新版本上；412 刷新时那条草稿已被清掉，因此显示的是别人刚写的内容。
  //
  // 与"换版本才清提示"合并成一个 effect：两者都由 detail 的 (id, notes) 驱动，拆开写会让
  // "清提示"盖掉同一轮刚算出来的"服务端备注已更新"，而且顺序依赖声明位置——太脆。
  useEffect(() => {
    if (!detail) {
      return;
    }
    if (lastVersionId.current !== detail.id) {
      lastVersionId.current = detail.id;
      setNotesError(null);
      setNotesNotice(null);
    }
    const draft = drafts.current.get(detail.id);
    setNotesDraft(resolveNotesDraft(drafts.current, detail.id, detail.notes));
    // 有草稿时界面恒显示草稿，服务端的新值被遮住了：不提示的话，用户会以为这就是全部事实，
    // 保存时静默覆盖别人的修改。草稿保留是刻意的（用户可能正在打字），所以补一句提示而不是丢草稿。
    if (
      serverNotesChanged({
        seenServerNotes: seenServerNotes.current.get(detail.id) ?? null,
        serverNotes: detail.notes,
        hasLocalDraft: draft !== undefined,
      })
    ) {
      setNotesNotice(SERVER_NOTES_CHANGED_NOTICE);
    }
    seenServerNotes.current.set(detail.id, detail.notes ?? '');
  }, [detail?.id, detail?.notes]);

  // 换版本 / 换来源根后重新给下载与保存一次机会：上一版的 403 DOWNLOAD_DISABLED 和在途标记
  // 不能粘过来。用 (版本 ID, 来源 ID) 当作用域而不是 [modelId]：换根不改 modelId 但会改
  // sourceId，而 412 之后的重取只是同一作用域刷新，不该让刚收起的按钮又冒出来。
  useEffect(() => {
    if (!detail) {
      return;
    }
    const next: DetailScope = { modelId: detail.id, sourceId: detail.sourceId };
    if (isCurrentScope(scope.current, next)) {
      return;
    }
    scope.current = next;
    setDownloadEnabled(true);
    setDownloadError(null);
    setDownloading(false);
    // 旧版本的保存还在路上时收尾会被同域校验挡掉，所以换作用域必须自己把这面旗放下，
    // 否则新版本的表单会一直显示"保存中…"。
    setNotesSaving(false);
  }, [detail?.id, detail?.sourceId]);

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
  useEffect(() => {
    if (policyEpoch === undefined) {
      return;
    }
    if (epochSeen === null) {
      setEpochSeen(policyEpoch);
      return;
    }
    if (epochSeen !== policyEpoch) {
      setEpochSeen(policyEpoch);
      // 代次变了：可见性与版本归属都可能已变，重取详情；viewer 的 key 也随之变化，
      // 旧视图被卸载（dispose 纹理），不会继续持有撤权前加载的资产。
      setReload((value) => value + 1);
    }
  }, [policyEpoch, epochSeen]);

  const notesDirty = detail !== null && notesDraft !== (detail.notes ?? '');

  const saveNotes = (event: FormEvent<HTMLFormElement>): void => {
    event.preventDefault();
    if (!detail || notesSaving) {
      return;
    }
    // 发请求时就把作用域钉住：响应回来时拿它和"此刻的作用域"比，而不是和某个可疑的闭包值比。
    const savedForScope: DetailScope = { modelId: detail.id, sourceId: detail.sourceId };
    setNotesSaving(true);
    setNotesError(null);
    setNotesNotice(null);
    api
      .patchModel(savedForScope.modelId, { notes: notesDraft }, modelETag(savedForScope.modelId, detail.rowVersion))
      .then((next) => {
        // 响应回来时用户可能已经切到别的版本：写回会把标题/高亮/下载目标拽回旧版本。
        if (
          !shouldWriteBackSavedDetail({
            savedForScope,
            currentScope: scope.current,
            responseModelId: next.id,
          })
        ) {
          return;
        }
        drafts.current.set(next.id, next.notes ?? '');
        // 这次改动是我们自己写下去的，不是"别人改了"；先把基准挪过去，免得下面那条
        // effect 把"已保存"改写成"服务端备注已更新"。
        seenServerNotes.current.set(next.id, next.notes ?? '');
        // PATCH 响应可能不带 versions（契约里是可选字段）：沿用已加载的列表，
        // 否则保存一次备注就把版本面板写成空，看着像版本被删了。
        setDetail((previous) => (previous === null ? next : mergeSavedDetail(previous, next)));
        setNotesNotice('已保存');
      })
      .catch((cause: unknown) => {
        // 401 是会话级的，无论用户现在看的是哪个版本都要回登录页。
        if (cause instanceof ApiError && cause.status === 401) {
          onSessionExpired();
          return;
        }
        if (cause instanceof ApiError && cause.status === 412) {
          // 这条草稿基于已过期的 rowVersion，服务端已经不认它了，无论用户此刻在哪个版本都删掉
          // （按 modelId 存，删不到新版本的草稿）。
          drafts.current.delete(savedForScope.modelId);
        }
        // 迟到的失败和迟到的成功一样危险：用户已经切走时，这条错误属于旧版本——不能挂到
        // 新版本的备注框下，也不能因为旧版本的冲突去重取新版本（那会让新版本闪一下）。
        if (!isCurrentScope(scope.current, savedForScope)) {
          return;
        }
        if (cause instanceof ApiError && cause.status === 412) {
          setNotesError('已被其他人修改，已刷新');
          setReload((value) => value + 1);
          return;
        }
        setNotesError((cause instanceof ApiError ? notesFieldError(cause) : null) ?? describeError(cause));
      })
      .finally(() => {
        // 收尾也只收自己那一份：新版本可能已经在保存它自己的备注了。
        if (isCurrentScope(scope.current, savedForScope)) {
          setNotesSaving(false);
        }
      });
  };

  const startDownload = (): void => {
    if (!detail || downloading) {
      return;
    }
    const downloadForScope: DetailScope = { modelId: detail.id, sourceId: detail.sourceId };
    setDownloading(true);
    setDownloadError(null);
    api
      .downloadPackage(downloadForScope.modelId)
      .then((file) => saveBlob(file.blob, file.filename))
      .catch((cause: unknown) => {
        if (cause instanceof ApiError && cause.status === 401) {
          onSessionExpired();
          return;
        }
        // 403 说的是"这一版不提供下载"，不是"这台机器上的下载都关了"：迟到的 403 不得
        // 收掉用户已经切过去的新版本按钮。
        if (!isCurrentScope(scope.current, downloadForScope)) {
          return;
        }
        if (cause instanceof ApiError && cause.status === 403 && cause.code === 'DOWNLOAD_DISABLED') {
          // 不是错误而是一种能力开关：把按钮整个收掉，只留一行说明。
          setDownloadEnabled(false);
          return;
        }
        // 409 在这里的含义是"来源不可用"，413 是"包太大"；通用文案会说成"数据已变化，请刷新"，
        // 对着下载按钮讲不通，所以在下载分支单独映射。
        setDownloadError(downloadErrorMessage(cause) ?? describeError(cause));
      })
      .finally(() => {
        if (isCurrentScope(scope.current, downloadForScope)) {
          setDownloading(false);
        }
      });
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
            {downloadError ? (
              <p className="banner banner-error" role="alert">
                {downloadError}
              </p>
            ) : null}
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
                    onChange={(event) => {
                      setNotesDraft(event.target.value);
                      // 边打边记：切到别的版本再切回来时，草稿还在。
                      drafts.current.set(detail.id, event.target.value);
                    }}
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
              <ModelViewer
                key={`${detail.id}:${published.id}:${epochSeen ?? 0}`}
                modelId={detail.id}
                revisionId={published.id}
                channel="library"
              />
            ) : (
              <div className="viewer-fallback">
                <strong>预览不可用</strong>
                <p className="muted">原因：{previewReason || 'PREVIEW_UNAVAILABLE'}</p>
                <p className="muted small">检索、标签与诊断仍然可用。</p>
              </div>
            )}
          </section>

          <MetadataEditor
            detail={detail}
            role={role}
            onSaved={(next) => setDetail(next)}
            onConflict={() => setReload((value) => value + 1)}
            onSessionExpired={onSessionExpired}
          />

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
