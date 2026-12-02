/**
 * 组成员编辑器。
 *
 * 为什么需要专门一块界面：`PUT /admin/groups/{id}/members` 是**整体替换**，而组是受限标签
 * 的唯一授权依据。此前界面上只有一个"逗号分隔的用户 ID"输入框：既看不到现在有谁，也看不出
 * 自己正在清空谁——清空输入框点保存就等于把该组的读取权限一次性撤光，而且没有任何提示。
 *
 * 现在的形状：
 *   - 打开就回显**当前成员**（复选框 + 用户名），不靠用户自己记 ID；
 *   - 有移除时保存需要二次确认，并明确写出"将移除 N 人"，因为那会立刻改变谁能读什么；
 *   - 只加不减时直接保存（无破坏性）；
 *   - 账号列表有上限时明说，避免用户以为"没列出来的人不在组里"。
 */

import { useCallback, useEffect, useMemo, useState, type ReactNode } from 'react';

import { ApiError, api, type Group, type User } from '../../api/client';
import { describeError } from '../../components/ui';

export interface GroupMembersEditorProps {
  readonly group: Group;
  readonly users: readonly User[];
  /** 账号列表是否被服务端上限截断（截断时提示"未列出的账号不在此处管理"）。 */
  readonly usersTruncated: boolean;
  readonly onSaved: () => void;
  readonly onSessionExpired: () => void;
}

export function GroupMembersEditor({
  group,
  users,
  usersTruncated,
  onSaved,
  onSessionExpired,
}: GroupMembersEditorProps): ReactNode {
  const [current, setCurrent] = useState<readonly string[] | null>(null);
  const [draft, setDraft] = useState<Set<string>>(() => new Set());
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [confirming, setConfirming] = useState(false);

  useEffect(() => {
    let cancelled = false;
    setCurrent(null);
    setError(null);
    setNotice(null);
    setConfirming(false);
    api
      .listGroupMembers(group.id)
      .then((ids) => {
        if (cancelled) {
          return;
        }
        setCurrent(ids);
        setDraft(new Set(ids));
      })
      .catch((cause: unknown) => {
        if (cancelled) {
          return;
        }
        if (cause instanceof ApiError && cause.status === 401) {
          onSessionExpired();
          return;
        }
        setError(cause);
      });
    return () => {
      cancelled = true;
    };
  }, [group.id, onSessionExpired]);

  const removed = useMemo(
    () => (current ?? []).filter((id) => !draft.has(id)),
    [current, draft],
  );
  const added = useMemo(
    () => [...draft].filter((id) => !(current ?? []).includes(id)),
    [current, draft],
  );
  const dirty = removed.length > 0 || added.length > 0;

  const usernameOf = useCallback(
    (id: string): string => users.find((user) => user.id === id)?.username ?? id,
    [users],
  );

  const save = useCallback(async () => {
    setBusy(true);
    setError(null);
    setNotice(null);
    try {
      await api.setGroupMembers(group.id, [...draft]);
      setCurrent([...draft]);
      setConfirming(false);
      setNotice(
        `已保存：${draft.size} 个成员${removed.length > 0 ? `（移除 ${removed.length} 人）` : ''}。`,
      );
      onSaved();
    } catch (cause) {
      if (cause instanceof ApiError && cause.status === 401) {
        onSessionExpired();
        return;
      }
      setError(cause);
    } finally {
      setBusy(false);
    }
  }, [draft, group.id, removed.length, onSaved, onSessionExpired]);

  return (
    <div>
      <h3>组成员</h3>
      {current === null && !error ? <p className="muted small">正在读取成员…</p> : null}
      {error ? (
        <p className="banner banner-error" role="alert">
          {describeError(error)}
        </p>
      ) : null}

      {current !== null ? (
        <>
          {users.length === 0 ? <p className="muted">还没有账户可加入。</p> : null}
          <ul className="rows">
            {users.map((user) => (
              <li key={user.id} className="row">
                <label className="inline grow">
                  <input
                    type="checkbox"
                    checked={draft.has(user.id)}
                    disabled={busy}
                    onChange={(event) => {
                      setNotice(null);
                      setConfirming(false);
                      setDraft((previous) => {
                        const next = new Set(previous);
                        if (event.target.checked) {
                          next.add(user.id);
                        } else {
                          next.delete(user.id);
                        }
                        return next;
                      });
                    }}
                  />
                  {user.username}
                  <span className="muted small"> · {user.role}</span>
                  {user.active ? null : <span className="muted small"> · 已停用</span>}
                </label>
              </li>
            ))}
          </ul>
          {usersTruncated ? (
            <p className="muted small">
              只列出了前 100 个账户：未列出的账号不会因为这次保存被移出组（保存用的是回显的成员集合 +
              你的勾选）。
            </p>
          ) : null}

          {dirty ? (
            <p className="muted small">
              将变更：
              {added.length > 0 ? ` 添加 ${added.map(usernameOf).join('、')}；` : ''}
              {removed.length > 0 ? ` 移除 ${removed.map(usernameOf).join('、')}；` : ''}
              保存后立即改变"谁能读受限标签下的模型"。
            </p>
          ) : (
            <p className="muted small">没有改动。</p>
          )}

          {confirming ? (
            <div className="banner banner-warn" role="alert">
              <span>
                确认移除 {removed.length} 人（{removed.map(usernameOf).join('、')}）？他们会立即失去该组带来的读取权限。
              </span>
              <button type="button" onClick={() => void save()} disabled={busy}>
                {busy ? '保存中…' : '确认保存'}
              </button>
              <button type="button" onClick={() => setConfirming(false)} disabled={busy}>
                取消
              </button>
            </div>
          ) : (
            <div className="columns">
              <button
                type="button"
                disabled={busy || !dirty}
                onClick={() => {
                  if (removed.length > 0) {
                    setConfirming(true);
                    return;
                  }
                  void save();
                }}
              >
                {busy ? '保存中…' : '保存成员'}
              </button>
              <button
                type="button"
                disabled={busy || !dirty}
                onClick={() => setDraft(new Set(current))}
              >
                撤销改动
              </button>
            </div>
          )}

          {notice ? (
            <p className="banner banner-ok" role="status">
              {notice}
            </p>
          ) : null}
        </>
      ) : null}
    </div>
  );
}
