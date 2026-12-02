/** 共享的只读展示组件：全部用文本节点渲染服务端/IR 文本，绝不注入 HTML。 */

import type { ReactNode } from 'react';

import { ApiError } from '../api/client';
import type { components } from '../api/schema';

type CapabilitySet = components['schemas']['CapabilitySet'];
type CapabilityStatus = components['schemas']['CapabilityStatus'];
type Diagnostic = components['schemas']['Diagnostic'];
type Tag = components['schemas']['Tag'];
type ModelState = components['schemas']['ModelState'];

const CAPABILITY_LABELS: Record<keyof CapabilitySet, string> = {
  indexed: '索引',
  static: '静态预览',
  wheel: '轮盘',
};

const STATUS_LABELS: Record<CapabilityStatus, string> = {
  ok: '可用',
  partial: '部分',
  unavailable: '不可用',
};

const STATE_LABELS: Record<ModelState, string> = {
  published: '已发布',
  pending_review: '待审核',
  rejected: '已拒绝',
  unavailable: '不可用',
};

export function CapabilityBadges({ capability }: { capability: CapabilitySet }): ReactNode {
  return (
    <ul className="badges" aria-label="预览能力">
      {(Object.keys(CAPABILITY_LABELS) as Array<keyof CapabilitySet>).map((key) => {
        const status = capability[key];
        return (
          <li key={key} className={`badge badge-${status}`} title={`${CAPABILITY_LABELS[key]}：${STATUS_LABELS[status]}`}>
            <span className="badge-name">{CAPABILITY_LABELS[key]}</span>
            <span className="badge-value">{STATUS_LABELS[status]}</span>
          </li>
        );
      })}
    </ul>
  );
}

export function StateBadge({ state }: { state: ModelState }): ReactNode {
  return <span className={`state state-${state}`}>{STATE_LABELS[state] ?? state}</span>;
}

export function TagChips({ tags }: { tags: readonly Tag[] }): ReactNode {
  if (tags.length === 0) {
    return <span className="muted">无标签</span>;
  }
  return (
    <ul className="chips">
      {tags.map((tag) => (
        <li key={tag.id} className={`chip chip-${tag.type}`}>
          <span className="chip-type">{tag.type}</span>
          <span className="chip-name">{tag.name}</span>
        </li>
      ))}
    </ul>
  );
}

export function Diagnostics({ diagnostics }: { diagnostics: readonly Diagnostic[] | undefined }): ReactNode {
  if (!diagnostics || diagnostics.length === 0) {
    return null;
  }
  return (
    <ul className="diagnostics">
      {diagnostics.map((item, index) => (
        <li key={`${item.code}-${item.scopeId ?? ''}-${index}`}>
          <code>{item.code}</code>
          {item.scopeId ? <span className="muted"> · {item.scopeId}</span> : null}
          {item.message ? <span className="diag-message">{item.message}</span> : null}
        </li>
      ))}
    </ul>
  );
}

export function formatTime(iso: string | undefined): string {
  if (!iso) {
    return '—';
  }
  const date = new Date(iso);
  return Number.isNaN(date.getTime()) ? iso : date.toLocaleString('zh-CN');
}

export function describeError(error: unknown): string {
  if (error instanceof ApiError) {
    switch (error.status) {
      case 401:
        return '会话已失效，请重新登录。';
      case 403:
        return '当前账户没有执行该操作的权限。';
      case 404:
        return '不存在或当前账户不可见。';
      case 409:
        return error.code === 'CURSOR_STALE'
          ? '查询游标已失效（筛选或权限已变化），请重新检索。'
          : '数据已变化，请刷新后重试。';
      case 412:
        return '数据已被他人修改，请刷新后重试。';
      case 413:
        return '请求内容过大。';
      case 422:
        return '请求内容不符合要求。';
      case 429:
        return '操作过于频繁，请稍后重试。';
      default:
        return error.message || `请求失败（${error.status}）`;
    }
  }
  if (error instanceof Error) {
    if (error.name === 'AbortError') {
      return '请求已取消。';
    }
    if (error.name === 'InvalidIRError') {
      return `预览数据校验失败：${error.message}`;
    }
    return error.message;
  }
  // 状态机把 API 错误规约为 { code, message }，这里同样按文本展示，不注入 HTML。
  if (typeof error === 'object' && error !== null && 'message' in error) {
    const record = error as { code?: unknown; message?: unknown };
    if (typeof record.message === 'string' && record.message.length > 0) {
      return typeof record.code === 'string' && record.code.length > 0
        ? `${record.message}（${record.code}）`
        : record.message;
    }
  }
  return '未知错误。';
}

export function ErrorBanner({
  error,
  onRetry,
}: {
  error: unknown;
  onRetry?: () => void;
}): ReactNode {
  // 请求 ID 给用户可复制的排障锚点：没有它，运维只能在日志里按时间窗捞。
  // 只在服务端给了 ID 时显示（网络错误没有）。
  const requestId = error instanceof ApiError ? error.requestId : '';
  return (
    <div className="banner banner-error" role="alert">
      <span>{describeError(error)}</span>
      {requestId ? (
        <span className="muted small">
          请求 ID <code>{requestId}</code>
        </span>
      ) : null}
      {onRetry ? (
        <button type="button" className="link" onClick={onRetry}>
          重试
        </button>
      ) : null}
    </div>
  );
}

export function Loading({ label = '加载中…' }: { label?: string }): ReactNode {
  return (
    <p className="loading" role="status">
      {label}
    </p>
  );
}

export function Empty({ label }: { label: string }): ReactNode {
  return <p className="empty">{label}</p>;
}
