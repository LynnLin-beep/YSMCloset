// @vitest-environment jsdom
/**
 * 详情页的组件级回归测试（api client 全部 mock，不起服务、不发网络请求）。
 *
 * 为什么需要这一层：`features/detail/versions.test.ts` 里的纯逻辑一直是对的，逃逸的
 * bug 都出在**接线**上——PATCH 响应缺 `versions` 时把版本面板写成空、迟到的保存/下载
 * 响应落到用户已经切过去的新版本上。纯函数测不到"响应写进了哪个 state、什么时机写"，
 * 只有把组件真渲染出来才看得见。
 *
 * 环境：只有本文件用 jsdom（首行 `@vitest-environment` 按文件覆盖），其余单测仍跑在
 * node 上，不为纯逻辑付 DOM 的代价。
 */

import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { useCallback, useState, type ReactNode } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { ApiError, type ModelDetail, type ModelVersion } from '../api/client';

const mocks = vi.hoisted(() => ({
  getModel: vi.fn(),
  patchModel: vi.fn(),
  downloadPackage: vi.fn(),
}));

// 只替换 api client 的三个方法：ApiError 等其余导出保持真身，否则组件里的
// `instanceof ApiError` 判定会失效，测出来的是"假的通过"。
vi.mock('../api/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../api/client')>();
  return { ...actual, api: { ...actual.api, ...mocks } };
});

// 3D 预览与这些回归无关：真渲染会去动态 import three 并探测 WebGL2。
vi.mock('../viewer/ModelViewer', () => ({ ModelViewer: () => null }));

import { DetailPage } from './DetailPage';

const VERSION_A = 'm-110';
const VERSION_B = 'm-19';

const versionRow = (input: Partial<ModelVersion> & { readonly modelId: string }): ModelVersion => ({
  versionLabel: '',
  versionSort: 0,
  state: 'published',
  capability: { indexed: 'ok', static: 'ok', wheel: 'ok' },
  isCurrent: false,
  ...input,
});

const detail = (input: Partial<ModelDetail> & { readonly id: string }): ModelDetail => ({
  displayName: '一个模型',
  state: 'published',
  rowVersion: 1,
  updatedAt: '2026-01-01T00:00:00Z',
  tags: [],
  capability: { indexed: 'ok', static: 'ok', wheel: 'ok' },
  groupKey: 'g',
  groupTitle: '一个模型',
  versionLabel: '1.0',
  versionSort: 1,
  versionCount: 1,
  sourceId: 'src-a',
  sourceStatus: 'active',
  ...input,
});

/** 同组两个版本：1.10 是入口版本，1.9 是用户可以切过去的另一条。 */
const versionRows: ModelVersion[] = [
  versionRow({ modelId: VERSION_A, versionLabel: '1.10', versionSort: 1_010_000_000 }),
  versionRow({ modelId: VERSION_B, versionLabel: '1.9', versionSort: 1_009_000_000 }),
];

const detailA = (input: Partial<ModelDetail> = {}): ModelDetail =>
  detail({ id: VERSION_A, displayName: '模型 1.10', versions: versionRows, ...input });

const detailB = (input: Partial<ModelDetail> = {}): ModelDetail =>
  detail({ id: VERSION_B, displayName: '模型 1.9', versions: versionRows, ...input });

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((done, fail) => {
    resolve = done;
    reject = fail;
  });
  return { promise, resolve, reject };
}

/** 把 onSelectVersion 接到真实的路由状态上：点版本列表 = 换 modelId 重取详情。 */
function Harness({
  initialModelId,
  role = 'editor',
  policyEpoch,
}: {
  initialModelId: string;
  role?: string;
  policyEpoch?: number;
}): ReactNode {
  const [modelId, setModelId] = useState(initialModelId);
  // 回调必须稳定：`onSessionExpired` 是详情取数 effect 的依赖，内联箭头函数会让每次渲染
  // 都变成"换了依赖"，于是每次父组件渲染都重打一次数据库（真实 App 里它是 useCallback
  // 的，这里对齐）。
  const onBack = useCallback(() => undefined, []);
  const onSessionExpired = useCallback(() => undefined, []);
  return (
    <DetailPage
      modelId={modelId}
      role={role}
      policyEpoch={policyEpoch}
      onSelectVersion={setModelId}
      onBack={onBack}
      onSessionExpired={onSessionExpired}
    />
  );
}

const heading = (name: string) => screen.findByRole('heading', { level: 1, name });
// 备注框必须**按标签**取：详情页现在还有"显示名"和"添加标签"两个文本输入，
// 用 getByRole('textbox') 会命中多个元素（元数据编辑器是后加的）。
const notesBox = () => screen.getByLabelText(/版本备注/) as HTMLTextAreaElement;
const switchTo = (label: string) => fireEvent.click(screen.getByRole('button', { name: new RegExp(`^${label}`) }));

beforeEach(() => {
  mocks.getModel.mockReset();
  mocks.patchModel.mockReset();
  mocks.downloadPackage.mockReset();
});

afterEach(() => {
  // vitest 没开 globals，RTL 的自动 cleanup 不会注册，必须显式清。
  cleanup();
});

describe('DetailPage 备注保存', () => {
  it('保存备注后版本面板仍在：PATCH 响应不含 versions 时沿用已有列表', async () => {
    mocks.getModel.mockResolvedValue(detailA());
    // 终审 bug 的形态：PATCH 回了详情，但没有 versions 键（契约里它是可选字段）。
    // 用基础 detail() 而不是 detailA()——后者会带上版本列表，就复现不出这个 bug 了。
    mocks.patchModel.mockResolvedValue(detail({ id: VERSION_A, displayName: '模型 1.10', notes: '新备注' }));

    render(<Harness initialModelId={VERSION_A} />);
    await heading('模型 1.10');

    fireEvent.change(notesBox(), { target: { value: '新备注' } });
    fireEvent.click(screen.getByRole('button', { name: '保存备注' }));

    await screen.findByText('已保存');

    // 版本面板必须还在：保存一次备注不该让用户丢掉版本导航。
    expect(screen.getByRole('heading', { level: 2, name: '版本' })).toBeTruthy();
    expect(screen.getByText(/共 2 个可见版本/)).toBeTruthy();
    expect(screen.getByRole('button', { name: /^1\.9/ })).toBeTruthy();
  });

  it('迟到的保存响应不覆盖新版本：旧版本 PATCH 晚于新版本详情落地', async () => {
    mocks.getModel.mockImplementation((id: string) => Promise.resolve(id === VERSION_A ? detailA() : detailB()));
    const pending = deferred<ModelDetail>();
    mocks.patchModel.mockReturnValue(pending.promise);

    render(<Harness initialModelId={VERSION_A} />);
    await heading('模型 1.10');

    fireEvent.change(notesBox(), { target: { value: '1.10 的备注' } });
    fireEvent.click(screen.getByRole('button', { name: '保存备注' }));

    // 保存还没回来，用户切到 1.9，且 1.9 的详情先落地。
    switchTo('1.9');
    await heading('模型 1.9');

    // 旧版本的 PATCH 现在才返回。
    await act(async () => {
      pending.resolve(detailA({ notes: '1.10 的备注', rowVersion: 2 }));
    });

    // 界面必须还是 1.9：标题、版本高亮、保存按钮都不能被旧响应拽回去。
    expect(screen.getByRole('heading', { level: 1, name: '模型 1.9' })).toBeTruthy();
    expect(screen.queryByRole('heading', { level: 1, name: '模型 1.10' })).toBeNull();
    // 也不能把新版本的表单卡死在"保存中…"（旧请求的收尾不该动新版本）。
    await waitFor(() => {
      expect(screen.getByRole('button', { name: '保存备注' })).toBeTruthy();
    });
  });

  it('迟到的保存失败不落到新版本上：412 不提示修改、也不触发重取', async () => {
    mocks.getModel.mockImplementation((id: string) => Promise.resolve(id === VERSION_A ? detailA() : detailB()));
    const pending = deferred<ModelDetail>();
    mocks.patchModel.mockReturnValue(pending.promise);

    render(<Harness initialModelId={VERSION_A} />);
    await heading('模型 1.10');

    fireEvent.change(notesBox(), { target: { value: '1.10 的备注' } });
    fireEvent.click(screen.getByRole('button', { name: '保存备注' }));

    switchTo('1.9');
    await heading('模型 1.9');
    const loadsBefore = mocks.getModel.mock.calls.length;

    // 1.10 的保存撞上乐观并发：这时候用户已经在看 1.9 了。
    await act(async () => {
      pending.reject(new ApiError(412, 'PRECONDITION_FAILED', 'resource version conflict'));
    });

    expect(screen.queryByText('已被其他人修改，已刷新')).toBeNull();
    // 也不该把 1.9 的详情重取一遍（旧版本的冲突不该让新版本闪一下）。
    expect(mocks.getModel.mock.calls.length).toBe(loadsBefore);
    expect(screen.getByRole('heading', { level: 1, name: '模型 1.9' })).toBeTruthy();
  });
});

describe('DetailPage 下载', () => {
  it('下载 403 只影响当前版本：切到另一个版本按钮恢复', async () => {
    mocks.getModel.mockImplementation((id: string) => Promise.resolve(id === VERSION_A ? detailA() : detailB()));
    mocks.downloadPackage.mockRejectedValue(new ApiError(403, 'DOWNLOAD_DISABLED', '下载未开启'));

    render(<Harness initialModelId={VERSION_A} />);
    await heading('模型 1.10');

    fireEvent.click(screen.getByRole('button', { name: '下载源包' }));
    await screen.findByText(/本机未开启源包下载/);
    expect(screen.queryByRole('button', { name: '下载源包' })).toBeNull();

    switchTo('1.9');
    await heading('模型 1.9');

    // 上一版的 403 是那一版的事实，不能粘到这一版上。
    await waitFor(() => {
      expect(screen.getByRole('button', { name: '下载源包' })).toBeTruthy();
    });
  });

  it('迟到的 403 不收掉新版本的下载按钮（也不让新版本卡在"准备下载…"）', async () => {
    mocks.getModel.mockImplementation((id: string) => Promise.resolve(id === VERSION_A ? detailA() : detailB()));
    const pending = deferred<never>();
    mocks.downloadPackage.mockReturnValue(pending.promise);

    render(<Harness initialModelId={VERSION_A} />);
    await heading('模型 1.10');

    fireEvent.click(screen.getByRole('button', { name: '下载源包' }));
    // 必须异步等：`准备下载…` 是点击引发的第二轮渲染，并发渲染下不保证在 fireEvent 返回前
    // flush（机器有负载、多个 worker 抢 CPU 时更容易错过）。断言内容一点没放宽——仍要求按钮
    // 就是"准备下载…"，只是给它一拍时间；放宽成"可能出现"会把真正的在途标记丢失也放过。
    await screen.findByRole('button', { name: '准备下载…' });

    switchTo('1.9');
    await heading('模型 1.9');

    // 换版本就是换作用域：新版本的按钮要重新可点，不能继承上一版的在途状态。
    await waitFor(() => {
      expect(screen.getByRole('button', { name: '下载源包' })).toBeTruthy();
    });

    // 1.10 的 403 现在才回来。
    await act(async () => {
      pending.reject(new ApiError(403, 'DOWNLOAD_DISABLED', '下载未开启'));
    });

    await waitFor(() => {
      expect(screen.getByRole('button', { name: '下载源包' })).toBeTruthy();
    });
    expect(screen.queryByText(/本机未开启源包下载/)).toBeNull();
  });
});

describe('DetailPage 备注草稿', () => {
  it('本地草稿遮蔽了服务端新值时会说一句，否则用户以为没变化', async () => {
    let serverNotes = '第一版备注';
    mocks.getModel.mockImplementation((id: string) =>
      Promise.resolve(
        id === VERSION_A ? detailA({ notes: serverNotes }) : detailB({ notes: '1.9 的备注' }),
      ),
    );

    render(<Harness initialModelId={VERSION_A} />);
    await heading('模型 1.10');

    fireEvent.change(notesBox(), { target: { value: '我的草稿' } });

    // 别人在服务端改了 1.10 的备注，用户这时切走又切回来（同版本重取）。
    serverNotes = '别人刚写的';
    switchTo('1.9');
    await heading('模型 1.9');
    switchTo('1.10');
    await heading('模型 1.10');

    await screen.findByText(/服务端备注已更新/);
    // 草稿仍然保留（丢草稿比提示更糟），但用户知道服务端已经变了。
    expect(notesBox().value).toBe('我的草稿');
  });
});

// 规范 §4.2：策略代次变化时要释放已加载的资产。详情响应不带代次，所以靠 App 从检索
// 响应里跟踪后传下来；这里断言"代次一变就重取详情"（viewer 的 key 也随之变化 ⇒ 卸载）。
describe('策略代次变化', () => {
  it('代次变化会重取详情（并因此重建 3D 视图）', async () => {
    mocks.getModel.mockResolvedValue(detailA());
    const view = render(<Harness initialModelId={VERSION_A} policyEpoch={7} />);
    await waitFor(() => expect(mocks.getModel).toHaveBeenCalledTimes(1));

    view.rerender(<Harness initialModelId={VERSION_A} policyEpoch={8} />);
    await waitFor(() => expect(mocks.getModel).toHaveBeenCalledTimes(2));
    // 代次没变时不该重取（否则每次父组件渲染都要打一次数据库）。
    view.rerender(<Harness initialModelId={VERSION_A} policyEpoch={8} />);
    await new Promise((resolve) => setTimeout(resolve, 50));
    expect(mocks.getModel).toHaveBeenCalledTimes(2);
  });
});
