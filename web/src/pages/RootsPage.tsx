/**
 * 来源目录（管理员）：入库的唯一入口。
 *
 * 为什么这一页必须存在：`POST /admin/roots` 是**把目录纳入库**的唯一途径（`ysmcloset scan`
 * 也要求根已在库里登记），而它此前只有 curl 能做。缺了这页，浏览器里完成"登录 →"之后
 * 就没有下一步了。
 *
 * 三条产品约束写在界面上，不靠记忆：
 *   - 路径是**服务端**文件系统上的路径，故意不提供路径浏览器（规范 §7.2）：
 *     给用户可控路径输入 = 把"管理员权限"变成"任意目录读取"；
 *   - `trusted` 关掉沙箱保护（沙箱不可用时仍解码），默认关闭；
 *   - "文件名 ↔ 标签同步"会**重命名该根下的用户文件**：必须先预演、再显式确认应用。
 *
 * 授权判定始终在服务端；本页按角色可见只是导航可读性。
 */

import { useCallback, useEffect, useState, type FormEvent, type ReactNode } from 'react';

import {
  ApiError,
  api,
  type FilenameSyncReport,
  type JobView,
  type Root,
} from '../api/client';
import { Empty, ErrorBanner, Loading, formatTime } from '../components/ui';

export interface RootsPageProps {
  readonly onSessionExpired: () => void;
}

/** 一次只允许一个动作在飞：`<rootId>:<action>`，用于禁用对应按钮并解释"为什么点不动"。 */
type BusyKey = `${string}:scan` | `${string}:flags` | `${string}:sync` | null;

const JOB_POLL_MS = 800;

const JOB_STATE_LABELS: Record<JobView['state'], string> = {
  queued: '排队中',
  running: '运行中',
  succeeded: '已完成',
  failed: '失败',
  canceled: '已取消',
};

const SYNC_REASON_LABELS: Record<string, string> = {
  UNCHANGED: '无改动',
  TAG_ADDED: '补了标签',
  RENAMED: '已改名',
  INVALID_NAME: '名字不合规',
  NO_MODEL: '尚未解析',
  TARGET_EXISTS: '目标名已存在',
  DISABLED: '该根未开启同步',
};

const SYNC_REASON_LABEL_FALLBACK = '其它';

export function RootsPage({ onSessionExpired }: RootsPageProps): ReactNode {
  const [roots, setRoots] = useState<readonly Root[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [reload, setReload] = useState(0);

  const [path, setPath] = useState('');
  const [label, setLabel] = useState('');
  const [trustedOnCreate, setTrustedOnCreate] = useState(false);
  const [creating, setCreating] = useState(false);

  const [busy, setBusy] = useState<BusyKey>(null);
  const [activeJob, setActiveJob] = useState<{ readonly rootId: string; readonly id: string } | null>(null);
  const [job, setJob] = useState<JobView | null>(null);
  const [report, setReport] = useState<{ readonly root: Root; readonly data: FilenameSyncReport } | null>(null);
  const [confirmApplyFor, setConfirmApplyFor] = useState<string | null>(null);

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
      .listRoots()
      .then((next) => {
        if (!cancelled) setRoots(next);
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

  // 扫描是异步作业：轮询到终态为止。用 setTimeout 自链（不是 setInterval）：
  // 慢响应下不会堆积请求，卸载时也能干净地停。
  useEffect(() => {
    if (activeJob === null) {
      return;
    }
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const tick = (): void => {
      api
        .getJob(activeJob.id)
        .then((next) => {
          if (cancelled) {
            return;
          }
          setJob(next);
          if (next.state === 'queued' || next.state === 'running') {
            timer = setTimeout(tick, JOB_POLL_MS);
          }
        })
        .catch((cause: unknown) => {
          if (!cancelled) handleError(cause);
        });
    };
    tick();
    return () => {
      cancelled = true;
      if (timer !== undefined) {
        clearTimeout(timer);
      }
    };
  }, [activeJob, handleError]);

  const createRoot = (event: FormEvent<HTMLFormElement>): void => {
    event.preventDefault();
    const trimmed = path.trim();
    if (trimmed === '' || creating) {
      return;
    }
    setCreating(true);
    setError(null);
    setNotice(null);
    api
      .createRoot(trimmed, label.trim(), trustedOnCreate)
      .then((created) => {
        setPath('');
        setLabel('');
        setTrustedOnCreate(false);
        setNotice(`已登记 ${created.path}（${created.trusted ? '可信' : '不可信'}）。点"扫描"开始入库。`);
        setReload((value) => value + 1);
      })
      .catch(handleError)
      .finally(() => setCreating(false));
  };

  const patchRoot = (root: Root, patch: Parameters<typeof api.patchRoot>[1]): void => {
    setBusy(`${root.id}:flags`);
    setError(null);
    setNotice(null);
    api
      .patchRoot(root.id, patch)
      .then(() => {
        // PATCH 返回 204，没有权威新值：按服务端已接受的口径就地更新，避免整表重拉。
        setRoots((current) => current.map((item) => (item.id === root.id ? { ...item, ...patch } : item)));
        setNotice('已保存（每个开关各写一条审计）。');
      })
      .catch(handleError)
      .finally(() => setBusy(null));
  };

  const scan = (root: Root): void => {
    setBusy(`${root.id}:scan`);
    setError(null);
    setNotice(null);
    setJob(null);
    api
      .scanRoot(root.id)
      .then((accepted) => setActiveJob({ rootId: root.id, id: accepted.jobId }))
      .catch(handleError)
      .finally(() => setBusy(null));
  };

  const sync = (root: Root, apply: boolean): void => {
    setBusy(`${root.id}:sync`);
    setError(null);
    setNotice(null);
    setConfirmApplyFor(null);
    api
      .syncFilenames(root.id, apply)
      .then((data) => {
        setReport({ root, data });
        if (apply) {
          setNotice(`已应用：改名 ${data.renamed} 个、补标签 ${data.tagged} 个。`);
          setReload((value) => value + 1);
        }
      })
      .catch(handleError)
      .finally(() => setBusy(null));
  };

  return (
    <div className="page roots-page">
      <header className="page-header">
        <h1>来源目录</h1>
        <button type="button" onClick={() => setReload((value) => value + 1)}>
          刷新
        </button>
      </header>
      <p className="muted small">
        路径是<strong>服务端</strong>文件系统上的路径；本页不提供路径浏览器，也不接受来自模型的路径。
        扫描只读取该目录，入库后仍需在审核队列里批准才会对外可见。
      </p>

      {notice ? (
        <p className="banner banner-ok" role="status">
          {notice}
        </p>
      ) : null}
      {error ? <ErrorBanner error={error} onRetry={() => setReload((value) => value + 1)} /> : null}
      {loading ? <Loading label="正在读取目录…" /> : null}

      <section className="panel">
        <h2>新增目录</h2>
        <form className="inline-form" onSubmit={createRoot}>
          <label>
            路径
            <input
              value={path}
              onChange={(event) => setPath(event.target.value)}
              placeholder="/srv/models"
              required
              maxLength={4096}
            />
          </label>
          <label>
            标签（可选）
            <input
              value={label}
              onChange={(event) => setLabel(event.target.value)}
              placeholder="主库"
              maxLength={200}
            />
          </label>
          <label className="inline">
            <input
              type="checkbox"
              checked={trustedOnCreate}
              onChange={(event) => setTrustedOnCreate(event.target.checked)}
            />
            信任该目录
          </label>
          <button type="submit" disabled={creating || path.trim() === ''}>
            {creating ? '添加中…' : '添加'}
          </button>
        </form>
        <p className="banner banner-warn small">
          「信任」= 允许在该根目录沙箱不可用时仍然解码。只对你自己放进去的文件开启；默认关闭。
        </p>
      </section>

      <section className="panel">
        <h2>现有目录</h2>
        {!loading && roots.length === 0 ? <Empty label="还没有登记任何目录。先在上面添加一个。" /> : null}
        <ul className="rows">
          {roots.map((root) => {
            const flagsBusy = busy === `${root.id}:flags`;
            const scanBusy = busy === `${root.id}:scan`;
            const syncBusy = busy === `${root.id}:sync`;
            const jobIsForThisRoot = activeJob?.rootId === root.id;
            return (
              <li key={root.id} className="row column">
                <div className="grow">
                  <strong>{root.label || root.path}</strong>
                  <p className="muted small">
                    <code>{root.path}</code> · {root.enabled ? '启用' : '停用'} · 建于{' '}
                    {formatTime(root.createdAt)}
                  </p>
                </div>

                <div className="columns">
                  <label className="inline">
                    <input
                      type="checkbox"
                      checked={root.trusted}
                      disabled={flagsBusy}
                      onChange={(event) => patchRoot(root, { trusted: event.target.checked })}
                    />
                    可信（关闭沙箱保护）
                  </label>
                  <label className="inline">
                    <input
                      type="checkbox"
                      checked={root.filenameTags}
                      disabled={flagsBusy}
                      onChange={(event) => patchRoot(root, { filenameTags: event.target.checked })}
                    />
                    文件名 ↔ 标签同步
                  </label>
                  <label className="inline">
                    <input
                      type="checkbox"
                      checked={root.downloadEnabled}
                      disabled={flagsBusy}
                      onChange={(event) => patchRoot(root, { downloadEnabled: event.target.checked })}
                    />
                    允许下载原包
                  </label>
                </div>

                <div className="columns">
                  <button type="button" disabled={scanBusy} onClick={() => scan(root)}>
                    {scanBusy ? '请求中…' : '扫描'}
                  </button>
                  <button type="button" disabled={syncBusy} onClick={() => sync(root, false)}>
                    {syncBusy ? '预演中…' : '预演同步'}
                  </button>
                  {confirmApplyFor === root.id ? (
                    <>
                      <button type="button" disabled={syncBusy} onClick={() => sync(root, true)}>
                        {syncBusy ? '应用中…' : '确认应用（会改文件名）'}
                      </button>
                      <button type="button" onClick={() => setConfirmApplyFor(null)}>
                        取消
                      </button>
                    </>
                  ) : (
                    <button
                      type="button"
                      disabled={syncBusy || !root.filenameTags}
                      title={root.filenameTags ? undefined : '先打开"文件名 ↔ 标签同步"'}
                      onClick={() => setConfirmApplyFor(root.id)}
                    >
                      应用同步…
                    </button>
                  )}
                </div>

                {jobIsForThisRoot && job ? (
                  <p className="muted small" role="status" aria-live="polite">
                    扫描作业 {job.id}：{JOB_STATE_LABELS[job.state] ?? job.state}
                    {job.lastError ? ` · ${job.lastError}` : ''}
                  </p>
                ) : null}
              </li>
            );
          })}
        </ul>
      </section>

      {report ? (
        <section className="panel">
          <header className="page-header">
            <h2>同步报告（{report.data.apply ? '已应用' : '预演，未改文件'}）</h2>
            <button type="button" className="link" onClick={() => setReport(null)}>
              关闭
            </button>
          </header>
          <p className="muted small">
            {report.root.label || report.root.path} · 扫描 {report.data.scanned} 个来源 · 补标签{' '}
            {report.data.tagged} · 改名 {report.data.renamed} · 跳过 {report.data.skipped}
          </p>
          {report.data.entries.length === 0 ? (
            <Empty label="没有需要同步的来源。" />
          ) : (
            <div className="table-wrap">
              <table>
                <caption className="muted small">逐来源结果（最多显示 200 条）</caption>
                <thead>
                  <tr>
                    <th scope="col">原路径</th>
                    <th scope="col">新路径</th>
                    <th scope="col">结果</th>
                    <th scope="col">标签</th>
                  </tr>
                </thead>
                <tbody>
                  {report.data.entries.slice(0, 200).map((entry) => (
                    <tr key={entry.sourceId}>
                      <td>
                        <code>{entry.oldRelPath}</code>
                      </td>
                      <td>{entry.newRelPath ? <code>{entry.newRelPath}</code> : '—'}</td>
                      <td>
                        {SYNC_REASON_LABELS[entry.reason] ?? entry.reason ?? SYNC_REASON_LABEL_FALLBACK}
                        {entry.detail ? <span className="muted small"> · {entry.detail}</span> : null}
                      </td>
                      <td className="muted small">
                        {[...(entry.createdTags ?? []), ...(entry.attachedTags ?? [])].join('、') || '—'}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </section>
      ) : null}
    </div>
  );
}
