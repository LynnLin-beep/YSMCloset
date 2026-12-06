// @vitest-environment jsdom
/**
 * 账户页的分页回归测试。
 *
 * 事故形状：`GET /admin/users` 接受 `cursor` 却不回传续页游标，界面只能显示第一页且
 * **没有任何"还有更多"的提示**。账户较多的部署里，后创建的管理员在界面上根本不存在
 * ——用户只会以为"没建成功"，然后在命令行里再建一个同名账户。
 */

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import type { Group, User } from '../api/client';

const mocks = vi.hoisted(() => ({
  listUsers: vi.fn(),
  listGroups: vi.fn(),
  listGroupMembers: vi.fn(),
  createUser: vi.fn(),
  updateUser: vi.fn(),
  createGroup: vi.fn(),
  setGroupMembers: vi.fn(),
}));

vi.mock('../api/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../api/client')>();
  return { ...actual, api: { ...actual.api, ...mocks } };
});

import { AccountsPage } from './AccountsPage';

function user(id: string, username: string): User {
  return { id, username, role: 'viewer', active: true, rowVersion: 1 };
}

beforeEach(() => {
  mocks.listUsers.mockResolvedValue({ items: [user('u1', 'alice')], nextCursor: 'u1' });
  mocks.listGroups.mockResolvedValue([] as Group[]);
  mocks.listGroupMembers.mockResolvedValue([]);
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe('AccountsPage 分页', () => {
  it('有游标时可加载更多，并追加而不是替换', async () => {
    mocks.listUsers
      .mockResolvedValueOnce({ items: [user('u1', 'alice')], nextCursor: 'u1' })
      .mockResolvedValueOnce({ items: [user('u2', 'bob')], nextCursor: null });

    render(<AccountsPage onSessionExpired={() => {}} />);
    expect(await screen.findByText('alice')).toBeTruthy();

    fireEvent.click(await screen.findByRole('button', { name: /加载更多账户/ }));

    await waitFor(() => expect(screen.getByText('bob')).toBeTruthy());
    expect(screen.getByText('alice')).toBeTruthy();
    expect(mocks.listUsers).toHaveBeenNthCalledWith(2, 'u1', expect.any(Number));
    await waitFor(() => expect(screen.getByText(/已加载全部 2 个账户/)).toBeTruthy());
  });

  it('没有游标时说明已加载全部', async () => {
    mocks.listUsers.mockResolvedValue({ items: [user('u1', 'alice')], nextCursor: null });
    render(<AccountsPage onSessionExpired={() => {}} />);
    expect(await screen.findByText(/已加载全部 1 个账户/)).toBeTruthy();
    expect(screen.queryByRole('button', { name: /加载更多账户/ })).toBeNull();
  });
});
