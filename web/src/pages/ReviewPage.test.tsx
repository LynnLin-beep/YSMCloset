// @vitest-environment jsdom
/**
 * 审核队列的续页回归测试（api client 全部 mock）。
 *
 * 事故形状：接口接受 cursor 却从不回传续页游标，于是队列只能显示第一页；而队列是
 * **最新优先**，积压超过一页后最早的待审条目永远不出现（看起来像"没人提交"）。
 * 这里钉"有游标就显示加载更多、点一下把更早的条目**追加**进来"。
 */

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import type { ReviewQueueItem } from '../api/client';

const mocks = vi.hoisted(() => ({
  listReviews: vi.fn(),
  listTags: vi.fn(),
  getReviewPreview: vi.fn(),
  decideReview: vi.fn(),
}));

vi.mock('../api/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../api/client')>();
  return { ...actual, api: { ...actual.api, ...mocks } };
});

// 审核页只在"展开预览"时才渲染 3D；预览与分页无关，替成空组件避免拉 three。
vi.mock('../viewer/ModelViewer', () => ({ ModelViewer: () => null }));

import { ReviewPage } from './ReviewPage';

function item(id: string, name: string): ReviewQueueItem {
  return {
    revisionId: id,
    modelId: `mdl-${id}`,
    displayName: name,
    state: 'pending_review',
    capability: { indexed: 'ok', static: 'ok', wheel: 'ok' },
    redacted: false,
    version: 1,
    submittedAt: '2026-01-01T00:00:00Z',
    updatedAt: '2026-01-01T00:00:00Z',
  };
}

beforeEach(() => {
  mocks.listTags.mockResolvedValue([]);
  mocks.listReviews.mockResolvedValue({
    items: [item('rev-new', '最新的')],
    nextCursor: 'cursor-1',
  });
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe('ReviewPage 分页', () => {
  it('有续页游标时显示"加载更早"，点击后追加而不是替换', async () => {
    mocks.listReviews
      .mockResolvedValueOnce({ items: [item('rev-new', '最新的')], nextCursor: 'cursor-1' })
      .mockResolvedValueOnce({ items: [item('rev-old', '更早的')], nextCursor: null });

    render(<ReviewPage onSessionExpired={() => {}} />);
    expect(await screen.findByText('最新的')).toBeTruthy();

    const more = await screen.findByRole('button', { name: /加载更早的待审条目/ });
    fireEvent.click(more);

    await waitFor(() => expect(screen.getByText('更早的')).toBeTruthy());
    // 追加语义：最新那条仍然在列表里（审核是逐条做的，翻页不能把当前工作项弄丢）。
    expect(screen.getByText('最新的')).toBeTruthy();
    // 第二次请求带上了第一页给的游标。
    expect(mocks.listReviews).toHaveBeenNthCalledWith(2, 'cursor-1', expect.any(Number));
    // 末页之后不再显示"加载更多"。
    await waitFor(() => expect(screen.getByText(/已加载全部 2 条待审条目/)).toBeTruthy());
  });

  it('没有游标时说明"已加载全部"', async () => {
    mocks.listReviews.mockResolvedValue({ items: [item('rev-only', '只有一条')], nextCursor: null });
    render(<ReviewPage onSessionExpired={() => {}} />);
    expect(await screen.findByText(/已加载全部 1 条待审条目/)).toBeTruthy();
    expect(screen.queryByRole('button', { name: /加载更早/ })).toBeNull();
  });
});
