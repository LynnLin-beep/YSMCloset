// @vitest-environment jsdom
/**
 * 标签策略页的组件级回归测试（api client 全部 mock，不起服务）。
 *
 * 为什么需要这一层：If-Match 的"服务端有没有校验"由 acceptance 的
 * TestTagPolicyIfMatchPreventsLostUpdate 钉住，但**客户端有没有真的带版本**只有渲染出组件
 * 才看得见——这两半都缺一不可：服务端做对了、客户端不带，撤销授权照样能被静默回滚；
 * 客户端带了、服务端不校验，412 永远不会出现。这个页面前一版就是"函数支持 ifMatch、
 * 页面从不传"的形状。
 *
 * 环境：与 DetailPage.test.tsx 一样只在本文件覆盖为 jsdom。
 */

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { ApiError, type Group, type PolicyImpact, type Tag, type TagPolicy } from '../api/client';

const mocks = vi.hoisted(() => ({
  listTags: vi.fn(),
  listTagPolicies: vi.fn(),
  listGroups: vi.fn(),
  getPolicyImpact: vi.fn(),
  setTagPolicy: vi.fn(),
  createTag: vi.fn(),
}));

// 只替换 api client 的方法：ApiError 保持真身，否则组件里的 `instanceof ApiError` 会失效。
vi.mock('../api/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../api/client')>();
  return { ...actual, api: { ...actual.api, ...mocks } };
});

import { TagPolicyPage } from './TagPolicyPage';

const TAGS: Tag[] = [{ id: 'tag-1', type: 'rating', name: 'R18', canonical: 'r18' }];
const GROUPS: Group[] = [{ id: 'group-a', name: 'A 组' }];
const POLICY: TagPolicy = {
  tagId: 'tag-1',
  groupIds: ['group-a'],
  updatedAt: '2026-01-01T00:00:00Z',
  version: 1735689600000123,
};
const IMPACT: PolicyImpact = { tagId: 'tag-1', affectedCount: 7, visibleToCaller: 2 };

beforeEach(() => {
  mocks.listTags.mockResolvedValue(TAGS);
  mocks.listTagPolicies.mockResolvedValue([POLICY]);
  mocks.listGroups.mockResolvedValue(GROUPS);
  mocks.getPolicyImpact.mockResolvedValue(IMPACT);
  mocks.setTagPolicy.mockResolvedValue(undefined);
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

// 选中标签（下拉在 <label>标签</label> 里），等影响面加载完。
async function selectTag(): Promise<void> {
  const select = await screen.findByLabelText(/标签/);
  fireEvent.change(select, { target: { value: 'tag-1' } });
  await waitFor(() => expect(mocks.getPolicyImpact).toHaveBeenCalledWith('tag-1'));
}

describe('TagPolicyPage', () => {
  it('保存时带上当前策略版本的 If-Match', async () => {
    render(<TagPolicyPage onSessionExpired={() => {}} />);
    await selectTag();

    fireEvent.click(screen.getByRole('button', { name: '保存策略' }));

    await waitFor(() => expect(mocks.setTagPolicy).toHaveBeenCalledTimes(1));
    const call = mocks.setTagPolicy.mock.calls[0];
    if (call === undefined) {
      throw new Error('setTagPolicy 未被调用');
    }
    const [tagId, groups, ifMatch] = call;
    expect(tagId).toBe('tag-1');
    expect(groups).toEqual(['group-a']);
    // 版本必须是 GET 下发的那个微秒值：用 updatedAt 拼会永远对不上（JS Date 只有毫秒）。
    expect(ifMatch).toBe('"p-tag-1-1735689600000123"');
    expect(await screen.findByText(/已保存/)).toBeTruthy();
  });

  it('412 时提示并发冲突，而不是当成保存成功', async () => {
    mocks.setTagPolicy.mockRejectedValue(new ApiError(412, 'PRECONDITION_FAILED', 'stale'));
    render(<TagPolicyPage onSessionExpired={() => {}} />);
    await selectTag();

    fireEvent.click(screen.getByRole('button', { name: '保存策略' }));

    expect(await screen.findByText(/策略已被别人修改/)).toBeTruthy();
    expect(screen.queryByText(/已保存/)).toBeNull();
  });
});
