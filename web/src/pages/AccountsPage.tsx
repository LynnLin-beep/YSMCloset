import { useCallback, useEffect, useState, type FormEvent, type ReactNode } from 'react';

import { ApiError, api, type Group, type User } from '../api/client';
import { Empty, ErrorBanner, Loading, formatTime } from '../components/ui';
import { GroupMembersEditor } from '../features/accounts/GroupMembersEditor';

const ROLES: readonly User['role'][] = ['viewer', 'editor', 'admin'];
// 账户列表的服务端单页上限（GET /admin/users 的 limit 上限是 100）。
const USERS_PAGE_LIMIT = 100;

export interface AccountsPageProps {
  readonly onSessionExpired: () => void;
}

export function AccountsPage({ onSessionExpired }: AccountsPageProps): ReactNode {
  const [users, setUsers] = useState<readonly User[]>([]);
  const [groups, setGroups] = useState<readonly Group[]>([]);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [reload, setReload] = useState(0);
  // 续页游标：账户超过一页时界面上要说明"还有更多"并能翻，否则后创建的管理员
  // 在界面上根本不存在（用户只会以为"没建成功"）。
  const [nextCursor, setNextCursor] = useState<string | null>(null);
  const [loadingMore, setLoadingMore] = useState(false);
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [role, setRole] = useState<User['role']>('viewer');
  const [groupName, setGroupName] = useState('');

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
    Promise.all([api.listUsers(null, USERS_PAGE_LIMIT), api.listGroups()])
      .then(([page, nextGroups]) => {
        if (!cancelled) {
          setUsers(page.items);
          setNextCursor(page.nextCursor);
          setGroups(nextGroups);
        }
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

  const loadMoreUsers = (): void => {
    if (nextCursor === null || loadingMore) {
      return;
    }
    setLoadingMore(true);
    setError(null);
    api
      .listUsers(nextCursor, USERS_PAGE_LIMIT)
      .then((page) => {
        // 追加而不是替换：正在编辑的角色/启用状态与已加载的行都不该被翻页弄丢。
        setUsers((current) => [...current, ...page.items]);
        setNextCursor(page.nextCursor);
      })
      .catch(handleError)
      .finally(() => setLoadingMore(false));
  };

  const createUser = async (event: FormEvent<HTMLFormElement>): Promise<void> => {
    event.preventDefault();
    setError(null);
    setNotice(null);
    try {
      await api.createUser({ username, password, role });
      setUsername('');
      setPassword('');
      setNotice('账户已创建。');
      setReload((value) => value + 1);
    } catch (cause) {
      handleError(cause);
    }
  };

  const patchUser = async (user: User, patch: { active?: boolean; role?: User['role'] }): Promise<void> => {
    setError(null);
    setNotice(null);
    try {
      const updated = await api.updateUser(user.id, { expectedRowVersion: user.rowVersion, ...patch });
      setUsers((current) => current.map((entry) => (entry.id === updated.id ? updated : entry)));
      setNotice(`已更新账户 ${updated.username}。`);
    } catch (cause) {
      if (cause instanceof ApiError && cause.status === 412) {
        setNotice('账户已被他人修改，请刷新后重试。');
      } else {
        handleError(cause);
      }
    }
  };

  const createGroup = async (event: FormEvent<HTMLFormElement>): Promise<void> => {
    event.preventDefault();
    setError(null);
    setNotice(null);
    try {
      await api.createGroup(groupName);
      setGroupName('');
      setNotice('组已创建。');
      setReload((value) => value + 1);
    } catch (cause) {
      handleError(cause);
    }
  };

  return (
    <div className="page accounts-page">
      <header className="page-header">
        <h1>账户与组</h1>
        <button type="button" onClick={() => setReload((value) => value + 1)}>
          刷新
        </button>
      </header>
      <p className="muted small">
        组是受限标签策略的唯一授权依据；管理员角色本身不授予受限资产读取权。所有变更有服务端审计。
      </p>

      {notice ? <p className="banner banner-ok">{notice}</p> : null}
      {error ? <ErrorBanner error={error} onRetry={() => setReload((value) => value + 1)} /> : null}
      {loading ? <Loading /> : null}

      <div className="columns">
        <section className="panel grow">
          <h2>账户</h2>
          {!loading && users.length === 0 ? <Empty label="没有账户。" /> : null}
          <ul className="rows">
            {users.map((user) => (
              <li key={user.id} className="row">
                <div className="grow">
                  <strong>{user.username}</strong>
                  <p className="muted small">
                    ID <code>{user.id}</code> · 创建于 {formatTime(user.createdAt)}
                  </p>
                </div>
                <label>
                  角色
                  <select
                    value={user.role}
                    onChange={(event) => void patchUser(user, { role: event.target.value as User['role'] })}
                  >
                    {ROLES.map((value) => (
                      <option key={value} value={value}>
                        {value}
                      </option>
                    ))}
                  </select>
                </label>
                <label className="inline">
                  <input
                    type="checkbox"
                    checked={user.active}
                    onChange={(event) => void patchUser(user, { active: event.target.checked })}
                  />
                  启用
                </label>
              </li>
            ))}
          </ul>

          <div className="pager">
            {nextCursor !== null ? (
              <button type="button" onClick={loadMoreUsers} disabled={loadingMore}>
                {loadingMore ? '加载中…' : `加载更多账户（已加载 ${users.length} 个）`}
              </button>
            ) : users.length > 0 ? (
              <span className="muted small">已加载全部 {users.length} 个账户</span>
            ) : null}
          </div>

          <form className="inline-form" onSubmit={(event) => void createUser(event)}>
            <h3>新建账户</h3>
            <input
              placeholder="用户名（3–128）"
              value={username}
              minLength={3}
              maxLength={128}
              onChange={(event) => setUsername(event.target.value)}
              required
            />
            <input
              placeholder="密码（至少 12 位）"
              type="password"
              value={password}
              minLength={12}
              maxLength={512}
              onChange={(event) => setPassword(event.target.value)}
              required
            />
            <select value={role} onChange={(event) => setRole(event.target.value as User['role'])}>
              {ROLES.map((value) => (
                <option key={value} value={value}>
                  {value}
                </option>
              ))}
            </select>
            <button type="submit">创建</button>
          </form>
        </section>

        <section className="panel grow">
          <h2>组</h2>
          {!loading && groups.length === 0 ? <Empty label="没有组。" /> : null}
          <ul className="rows">
            {groups.map((group) => (
              <li key={group.id} className="row column">
                <div>
                  <strong>{group.name}</strong>
                  <p className="muted small">
                    ID <code>{group.id}</code>
                  </p>
                </div>
                <GroupMembersEditor
                  group={group}
                  users={users}
                  usersTruncated={users.length >= USERS_PAGE_LIMIT}
                  onSaved={() => setReload((value) => value + 1)}
                  onSessionExpired={onSessionExpired}
                />
              </li>
            ))}
          </ul>

          <form className="inline-form" onSubmit={(event) => void createGroup(event)}>
            <h3>新建组</h3>
            <input
              placeholder="组名"
              value={groupName}
              maxLength={100}
              onChange={(event) => setGroupName(event.target.value)}
              required
            />
            <button type="submit">创建</button>
          </form>
        </section>
      </div>
    </div>
  );
}
