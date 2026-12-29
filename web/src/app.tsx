import { useCallback, useEffect, useRef, useState, type ReactNode } from 'react';

import { ApiError, api, bootstrapCsrf, type Account } from './api/client';
import { ErrorBanner, Loading } from './components/ui';
import { AccountsPage } from './pages/AccountsPage';
import { AuditPage } from './pages/AuditPage';
import { DetailPage } from './pages/DetailPage';
import { LoginPage } from './pages/LoginPage';
import { ReviewPage } from './pages/ReviewPage';
import { RootsPage } from './pages/RootsPage';
import { SearchPage } from './pages/SearchPage';
import { TagPolicyPage } from './pages/TagPolicyPage';

type Route =
  | { readonly name: 'search' }
  | { readonly name: 'detail'; readonly modelId: string }
  | { readonly name: 'review' }
  | { readonly name: 'roots' }
  | { readonly name: 'accounts' }
  | { readonly name: 'tags' }
  | { readonly name: 'audit' };

const NAV: ReadonlyArray<{ readonly name: Route['name']; readonly label: string; readonly admin: boolean }> = [
  { name: 'search', label: '检索', admin: false },
  { name: 'review', label: '审核队列', admin: true },
  // 来源目录是入库的唯一入口（`ysmcloset scan` 也要求根已登记），排在其他管理页前面。
  { name: 'roots', label: '来源目录', admin: true },
  { name: 'accounts', label: '账户与组', admin: true },
  { name: 'tags', label: '标签策略', admin: true },
  { name: 'audit', label: '审计', admin: true },
];

export function App(): ReactNode {
  const [account, setAccount] = useState<Account | null>(null);
  const [booting, setBooting] = useState(true);
  const [bootError, setBootError] = useState<unknown>(null);
  const [bootNonce, setBootNonce] = useState(0);
  const [route, setRoute] = useState<Route>({ name: 'search' });
  // 策略代次：账户建立时拿到一个，检索响应会带回服务端的当前值。
  // 变化意味着"可见集合可能已经变了"，必须释放已加载的预览资产（规范 §4.2）。
  const [policyEpoch, setPolicyEpoch] = useState<number | null>(null);
  const [policyNotice, setPolicyNotice] = useState<string | null>(null);
  const previousEpoch = useRef<number | null>(null);

  useEffect(() => {
    let cancelled = false;
    setBooting(true);
    setBootError(null);
    // 先做一次同源 GET，让服务端有机会种下 CSRF 双提交 Cookie（登录本身也是写请求）。
    void bootstrapCsrf().then(() =>
      api
        .me()
        .then((next) => {
          if (!cancelled) setAccount(next);
        })
        .catch((cause: unknown) => {
          if (cancelled) return;
          if (cause instanceof ApiError && cause.status === 401) {
            setAccount(null);
          } else {
            setBootError(cause);
          }
        })
        .finally(() => {
          if (!cancelled) setBooting(false);
        }),
    );
    return () => {
      cancelled = true;
    };
  }, [bootNonce]);

  useEffect(() => {
    if (account !== null) {
      setPolicyEpoch(account.policyEpoch);
    }
  }, [account]);

  useEffect(() => {
    if (policyEpoch === null) {
      return;
    }
    if (previousEpoch.current !== null && previousEpoch.current !== policyEpoch) {
      setPolicyNotice(
        `权限策略已变更（代次 ${previousEpoch.current} → ${policyEpoch}）：正在重新加载视图。` +
          '已经传输到浏览器的预览数据无法收回。',
      );
    }
    previousEpoch.current = policyEpoch;
  }, [policyEpoch]);

  // 稳定引用：SearchPage 的取数 effect 依赖它，身份变化会导致每次渲染都重查。
  const handlePolicyEpoch = useCallback((epoch: number) => setPolicyEpoch(epoch), []);

  const handleSessionExpired = useCallback((): void => {
    setAccount(null);
    setRoute({ name: 'search' });
  }, []);

  const logout = useCallback(async (): Promise<void> => {
    try {
      await api.logout();
    } catch {
      // 注销失败也要在本地回到登录页；服务端会按会话有效期处置。
    }
    handleSessionExpired();
  }, [handleSessionExpired]);

  if (booting) {
    return (
      <main className="boot">
        <Loading label="正在连接 YSMCloset 服务…" />
      </main>
    );
  }

  if (bootError) {
    return (
      <main className="boot">
        <ErrorBanner error={bootError} onRetry={() => setBootNonce((value) => value + 1)} />
      </main>
    );
  }

  if (!account) {
    return <LoginPage onSuccess={(next) => setAccount(next)} />;
  }

  // 导航项按角色显示只是界面可读性；授权判定始终在服务端（不在前端复制权限规则）。
  const isAdmin = account.user.role === 'admin';
  const visibleNav = NAV.filter((item) => !item.admin || isAdmin);

  return (
    <div className="app">
      <header className="app-header">
        <div className="brand">
          <span className="brand-mark">YSMCloset</span>
          <span className="brand-name">模型管理器</span>
        </div>
        <nav aria-label="主导航">
          {visibleNav.map((item) => (
            <button
              key={item.name}
              type="button"
              className={route.name === item.name ? 'active' : ''}
              aria-current={route.name === item.name ? 'page' : undefined}
              onClick={() => setRoute({ name: item.name } as Route)}
            >
              {item.label}
            </button>
          ))}
        </nav>
        <div className="account">
          <span>
            {account.user.username} · {account.user.role}
          </span>
          <span className="muted small">
            {account.groups.length > 0 ? account.groups.map((group) => group.name).join('、') : '无组'} · 策略代次{' '}
            {policyEpoch ?? account.policyEpoch}
          </span>
          <button type="button" onClick={() => void logout()}>
            注销
          </button>
        </div>
      </header>

      {policyNotice ? (
        <div className="banner banner-warn" role="status">
          <span>{policyNotice}</span>
          <button type="button" className="link" onClick={() => setPolicyNotice(null)}>
            知道了
          </button>
        </div>
      ) : null}

      <main className="app-main">
        {/*
          检索页**常驻**挂载（不随路由卸载）：从详情返回时关键词、分面选择与已加载的多页
          都还在原处。卸载重建会把这套上下文一起丢掉——用户筛到第 4 页、点开一个模型看
          十秒、点"返回检索"就回到空白页，是这套界面里最伤人的一次性摩擦。
        */}
        <div hidden={route.name !== 'search'}>
          <SearchPage
            onOpenModel={(modelId) => setRoute({ name: 'detail', modelId })}
            onSessionExpired={handleSessionExpired}
            onPolicyEpoch={handlePolicyEpoch}
          />
        </div>
        {route.name === 'detail' ? (
          <DetailPage
            modelId={route.modelId}
            role={account.user.role}
            policyEpoch={policyEpoch ?? undefined}
            onSelectVersion={(modelId) => setRoute({ name: 'detail', modelId })}
            onBack={() => setRoute({ name: 'search' })}
            onSessionExpired={handleSessionExpired}
          />
        ) : null}
        {route.name === 'review' ? <ReviewPage onSessionExpired={handleSessionExpired} /> : null}
        {route.name === 'roots' ? <RootsPage onSessionExpired={handleSessionExpired} /> : null}
        {route.name === 'accounts' ? <AccountsPage onSessionExpired={handleSessionExpired} /> : null}
        {route.name === 'tags' ? <TagPolicyPage onSessionExpired={handleSessionExpired} /> : null}
        {route.name === 'audit' ? <AuditPage onSessionExpired={handleSessionExpired} /> : null}
      </main>

      <footer className="app-footer">
        <span className="muted small">
          预览由浏览器渲染；不加载模型声明的远程 URL，模型文字按纯文本显示。已传输的预览数据无法被收回。
        </span>
      </footer>
    </div>
  );
}
