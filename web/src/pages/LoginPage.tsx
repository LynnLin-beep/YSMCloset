import { useState, type FormEvent, type ReactNode } from 'react';

import { ApiError, api, type Account } from '../api/client';
import { describeError } from '../components/ui';

export interface LoginPageProps {
  readonly onSuccess: (account: Account) => void;
}

export function LoginPage({ onSuccess }: LoginPageProps): ReactNode {
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);

  const submit = async (event: FormEvent<HTMLFormElement>): Promise<void> => {
    event.preventDefault();
    if (busy) {
      return;
    }
    setBusy(true);
    setError(null);
    try {
      const account = await api.login(username, password);
      onSuccess(account);
    } catch (cause) {
      setError(cause);
    } finally {
      setBusy(false);
    }
  };

  let message: string | null = null;
  if (error instanceof ApiError) {
    if (error.status === 401) {
      message = '用户名或密码错误。';
    } else if (error.status === 429) {
      message = '尝试过于频繁，请稍后再试。';
    } else {
      message = describeError(error);
    }
  } else if (error) {
    message = describeError(error);
  }

  return (
    <main className="login">
      <form className="login-card" onSubmit={(event) => void submit(event)}>
        <h1>YSMCloset</h1>
        <p className="muted">使用本地账户登录。没有匿名注册，也没有默认密码。</p>
        <label>
          用户名
          <input
            name="username"
            autoComplete="username"
            value={username}
            onChange={(event) => setUsername(event.target.value)}
            required
            maxLength={128}
          />
        </label>
        <label>
          密码
          <input
            name="password"
            type="password"
            autoComplete="current-password"
            value={password}
            onChange={(event) => setPassword(event.target.value)}
            required
            maxLength={512}
          />
        </label>
        {message ? (
          <p className="banner banner-error" role="alert">
            {message}
          </p>
        ) : null}
        <button type="submit" disabled={busy}>
          {busy ? '登录中…' : '登录'}
        </button>
      </form>
    </main>
  );
}
