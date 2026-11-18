import { useCallback, useEffect, useState, type FormEvent, type ReactNode } from 'react';

import { ApiError, api, type Group, type User } from '../api/client';
import { Empty, ErrorBanner, Loading, formatTime } from '../components/ui';

const ROLES: readonly User['role'][] = ['viewer', 'editor', 'admin'];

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
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [role, setRole] = useState<User['role']>('viewer');
  const [groupName, setGroupName] = useState('');
  const [members, setMembers] = useState<Record<string, string>>({});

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
    Promise.all([api.listUsers(null, 100), api.listGroups()])
      .then(([nextUsers, nextGroups]) => {
        if (!cancelled) {
          setUsers(nextUsers);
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

  const saveMembers = async (group: Group): Promise<void> => {
    const ids = (members[group.id] ?? '')
      .split(',')
      .map((value) => value.trim())
      .filter((value) => value.length > 0);
    setNotice(null);
    setError(null);
    try {
      await api.setGroupMembers(group.id, ids);
      setNotice(`已整体替换组 ${group.name} 的成员（${ids.length} 个用户 ID）。`);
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
                <label>
                  成员用户 ID（逗号分隔，整体替换）
                  <input
                    value={members[group.id] ?? ''}
                    onChange={(event) => setMembers({ ...members, [group.id]: event.target.value })}
                    placeholder="user-id-1, user-id-2"
                  />
                </label>
                <button type="button" onClick={() => void saveMembers(group)}>
                  保存成员
                </button>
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
