// @vitest-environment jsdom
/**
 * 组成员编辑器的回归测试（api client 全部 mock）。
 *
 * 这块界面最大的风险是**误撤销授权**：`PUT` 是整体替换，而组是受限标签的唯一授权依据。
 * 所以这里钉三件事：
 *   1. 打开就回显当前成员（不是让用户自己记 ID）；
 *   2. 有移除时必须二次确认，并把"移除谁"写出来；
 *   3. 只加不减时直接保存（无破坏性，不必多点一次）。
 */

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import type { Group, User } from '../../api/client';

const mocks = vi.hoisted(() => ({
  listGroupMembers: vi.fn(),
  setGroupMembers: vi.fn(),
}));

vi.mock('../../api/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../api/client')>();
  return { ...actual, api: { ...actual.api, ...mocks } };
});

import { GroupMembersEditor } from './GroupMembersEditor';

const group: Group = { id: 'grp-1', name: 'readers', createdAt: '2026-01-01T00:00:00Z' };

const users: User[] = [
  { id: 'u-alice', username: 'alice', role: 'viewer', active: true, rowVersion: 1 },
  { id: 'u-bob', username: 'bob', role: 'editor', active: true, rowVersion: 1 },
  { id: 'u-carol', username: 'carol', role: 'viewer', active: true, rowVersion: 1 },
];

function renderEditor(truncated = false) {
  const onSaved = vi.fn();
  render(
    <GroupMembersEditor
      group={group}
      users={users}
      usersTruncated={truncated}
      onSaved={onSaved}
      onSessionExpired={() => {}}
    />,
  );
  return { onSaved };
}

beforeEach(() => {
  mocks.listGroupMembers.mockResolvedValue(['u-alice', 'u-bob']);
  mocks.setGroupMembers.mockResolvedValue(undefined);
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe('GroupMembersEditor', () => {
  it('打开就回显当前成员', async () => {
    renderEditor();
    const alice = (await screen.findByLabelText(/alice/)) as HTMLInputElement;
    const bob = screen.getByLabelText(/bob/) as HTMLInputElement;
    const carol = screen.getByLabelText(/carol/) as HTMLInputElement;
    expect(alice.checked).toBe(true);
    expect(bob.checked).toBe(true);
    expect(carol.checked).toBe(false);
    expect(screen.getByText('没有改动。')).toBeTruthy();
  });

  it('移除成员需要二次确认，并写出移除谁', async () => {
    const { onSaved } = renderEditor();
    const alice = (await screen.findByLabelText(/alice/)) as HTMLInputElement;
    fireEvent.click(alice);

    // 保存前只是进入确认态，不能已经提交。
    fireEvent.click(screen.getByRole('button', { name: '保存成员' }));
    expect(mocks.setGroupMembers).not.toHaveBeenCalled();
    expect(screen.getByText(/确认移除 1 人（alice）/)).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: '确认保存' }));
    await waitFor(() => expect(mocks.setGroupMembers).toHaveBeenCalledWith('grp-1', ['u-bob']));
    await waitFor(() => expect(onSaved).toHaveBeenCalled());
  });

  it('只添加成员时直接保存（无破坏性）', async () => {
    renderEditor();
    const carol = (await screen.findByLabelText(/carol/)) as HTMLInputElement;
    fireEvent.click(carol);

    fireEvent.click(screen.getByRole('button', { name: '保存成员' }));
    await waitFor(() => expect(mocks.setGroupMembers).toHaveBeenCalledTimes(1));
    const [, ids] = mocks.setGroupMembers.mock.calls[0] as [string, string[]];
    expect([...ids].sort()).toEqual(['u-alice', 'u-bob', 'u-carol']);
  });

  it('撤销改动回到服务端状态', async () => {
    renderEditor();
    const carol = (await screen.findByLabelText(/carol/)) as HTMLInputElement;
    fireEvent.click(carol);
    fireEvent.click(screen.getByRole('button', { name: '撤销改动' }));
    expect((screen.getByLabelText(/carol/) as HTMLInputElement).checked).toBe(false);
    expect(screen.getByText('没有改动。')).toBeTruthy();
  });

  it('账号列表被截断时明说，避免误以为"没列出来的人不在组里"', async () => {
    renderEditor(true);
    await screen.findByLabelText(/alice/);
    expect(screen.getByText(/只列出了前 100 个账户/)).toBeTruthy();
  });
});
