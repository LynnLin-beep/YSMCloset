// @vitest-environment jsdom
/**
 * 来源目录页的组件级回归测试（api client 全部 mock）。
 *
 * 这一页是**入库的唯一入口**：`POST /admin/roots` 之外没有别的地方能把目录纳进库
 * （`ysmcloset scan` 也要求根已登记）。所以这里钉三件事：
 *   1. 新建目录时路径被 trim、trusted 显式传递（不要悄悄信任）；
 *   2. 三个开关各自走 PATCH，界面按服务端已接受的值就地更新；
 *   3. 扫描是异步作业——必须轮询到终态，且"改文件名"的动作要**二次确认**。
 */

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import type { JobView, Root } from '../api/client';

const mocks = vi.hoisted(() => ({
  listRoots: vi.fn(),
  createRoot: vi.fn(),
  patchRoot: vi.fn(),
  scanRoot: vi.fn(),
  getJob: vi.fn(),
  syncFilenames: vi.fn(),
}));

// 只替换 api 的方法：ApiError 保持真身（组件里用 instanceof 判定 401）。
vi.mock('../api/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../api/client')>();
  return { ...actual, api: { ...actual.api, ...mocks } };
});

import { RootsPage } from './RootsPage';

const ROOT: Root = {
  id: 'root-1',
  path: '/srv/models',
  label: '主库',
  enabled: true,
  trusted: false,
  filenameTags: false,
  downloadEnabled: true,
  createdAt: '2026-01-01T00:00:00Z',
};

const job = (state: JobView['state']): JobView => ({
  id: 'job-1',
  kind: 'scan_root',
  state,
  attempts: 1,
  createdAt: '2026-01-01T00:00:00Z',
  updatedAt: '2026-01-01T00:00:00Z',
});

beforeEach(() => {
  mocks.listRoots.mockResolvedValue([ROOT]);
  mocks.createRoot.mockResolvedValue({ ...ROOT, id: 'root-2', path: '/srv/new', label: '' });
  mocks.patchRoot.mockResolvedValue(undefined);
  mocks.scanRoot.mockResolvedValue({ jobId: 'job-1' });
  mocks.getJob.mockResolvedValue(job('succeeded'));
  mocks.syncFilenames.mockResolvedValue({
    rootId: ROOT.id,
    apply: false,
    scanned: 3,
    tagged: 1,
    renamed: 0,
    skipped: 2,
    entries: [],
  });
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe('RootsPage', () => {
  it('新建目录：路径 trim 后提交，trusted 默认关闭', async () => {
    render(<RootsPage onSessionExpired={() => {}} />);
    await screen.findByText('主库');

    fireEvent.change(screen.getByLabelText('路径'), { target: { value: '  /srv/models2  ' } });
    fireEvent.change(screen.getByLabelText('标签（可选）'), { target: { value: '副库' } });
    fireEvent.click(screen.getByRole('button', { name: '添加' }));

    await waitFor(() => expect(mocks.createRoot).toHaveBeenCalledTimes(1));
    expect(mocks.createRoot).toHaveBeenCalledWith('/srv/models2', '副库', false);
    expect(await screen.findByText(/已登记/)).toBeTruthy();
  });

  it('三个开关各自走 PATCH，并在界面上立即反映', async () => {
    render(<RootsPage onSessionExpired={() => {}} />);
    const trusted = await screen.findByLabelText(/可信（关闭沙箱保护）/);
    fireEvent.click(trusted);

    await waitFor(() => expect(mocks.patchRoot).toHaveBeenCalledWith('root-1', { trusted: true }));
    await waitFor(() => expect((screen.getByLabelText(/可信（关闭沙箱保护）/) as HTMLInputElement).checked).toBe(true));
    // 只改了 trusted：另外两个开关不该被顺手写一遍（每次都是一条审计）。
    expect(mocks.patchRoot).toHaveBeenCalledTimes(1);
  });

  it('扫描继续轮询到终态才显示完成', async () => {
    mocks.getJob.mockResolvedValueOnce(job('running')).mockResolvedValue(job('succeeded'));
    render(<RootsPage onSessionExpired={() => {}} />);
    await screen.findByText('主库');

    fireEvent.click(screen.getByRole('button', { name: '扫描' }));
    await waitFor(() => expect(mocks.scanRoot).toHaveBeenCalledWith('root-1'));

    // 轮询间隔 800ms：running 之后还会再问一次，最终显示"已完成"。
    await waitFor(() => expect(screen.getByText(/已完成/)).toBeTruthy(), { timeout: 4000 });
    expect(mocks.getJob.mock.calls.length).toBeGreaterThanOrEqual(2);
  });

  it('未开启文件名同步时"应用"按钮不可用（说明为什么）', async () => {
    render(<RootsPage onSessionExpired={() => {}} />);
    await screen.findByText('主库');
    const apply = screen.getByRole('button', { name: '应用同步…' });
    expect((apply as HTMLButtonElement).disabled).toBe(true);
    expect(apply.getAttribute('title')).toContain('文件名');
  });

  it('应用同步需要二次确认：第一下只进入确认态，不写文件', async () => {
    mocks.listRoots.mockResolvedValue([{ ...ROOT, filenameTags: true }]);
    render(<RootsPage onSessionExpired={() => {}} />);
    await screen.findByText('主库');

    fireEvent.click(screen.getByRole('button', { name: '应用同步…' }));
    expect(mocks.syncFilenames).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole('button', { name: /确认应用/ }));
    await waitFor(() => expect(mocks.syncFilenames).toHaveBeenCalledWith('root-1', true));
  });

  it('预演不改文件：apply=false', async () => {
    mocks.listRoots.mockResolvedValue([{ ...ROOT, filenameTags: true }]);
    render(<RootsPage onSessionExpired={() => {}} />);
    await screen.findByText('主库');

    fireEvent.click(screen.getByRole('button', { name: '预演同步' }));
    await waitFor(() => expect(mocks.syncFilenames).toHaveBeenCalledWith('root-1', false));
    expect(await screen.findByText(/预演，未改文件/)).toBeTruthy();
  });
});
