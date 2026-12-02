// @vitest-environment jsdom
/**
 * 批量打标工具条的组件级测试（api client 全部 mock）。
 *
 * 这一条链路有三处极易写错、且错了很难发现的地方，正好各一条用例：
 *   1. 每项带的是**选中时**的 rowVersion（不是"提交时列表里的"）；
 *   2. 超过 100 项要切批（服务端超限是整批 422，不会部分成功）；
 *   3. 412 不是"保存失败"而是并发保护生效——必须交给调用方刷新，且不谎报成功。
 */

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { ApiError } from '../../api/client';

const mocks = vi.hoisted(() => ({
  bulkTag: vi.fn(),
  suggest: vi.fn(),
}));

vi.mock('../../api/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../api/client')>();
  return { ...actual, api: { ...actual.api, ...mocks } };
});

import { BulkTagBar } from './BulkTagBar';

function selection(count: number): ReadonlyMap<string, number> {
  const map = new Map<string, number>();
  for (let i = 0; i < count; i += 1) {
    map.set(`mdl-${i}`, 10 + i);
  }
  return map;
}

function renderBar(selected: ReadonlyMap<string, number>) {
  const onApplied = vi.fn();
  const onClear = vi.fn();
  const onConflict = vi.fn();
  const onSessionExpired = vi.fn();
  render(
    <BulkTagBar
      selected={selected}
      onApplied={onApplied}
      onClear={onClear}
      onConflict={onConflict}
      onSessionExpired={onSessionExpired}
    />,
  );
  return { onApplied, onClear, onConflict, onSessionExpired };
}

async function pickTag(name: string): Promise<void> {
  fireEvent.change(screen.getByLabelText('查找标签'), { target: { value: 'mi' } });
  const option = await screen.findByRole('button', { name });
  fireEvent.click(option);
}

beforeEach(() => {
  mocks.suggest.mockResolvedValue([{ tagId: 'tag-miku', type: 'character', name: 'Miku', count: 5 }]);
  mocks.bulkTag.mockImplementation(async (body: { items: readonly unknown[] }) => ({
    updated: body.items.map((_, index) => ({ modelId: `mdl-${index}`, rowVersion: 1 })),
  }));
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe('BulkTagBar', () => {
  it('没有选中时什么都不渲染', () => {
    renderBar(new Map());
    expect(screen.queryByLabelText('批量打标')).toBeNull();
    expect(screen.queryByLabelText('查找标签')).toBeNull();
  });

  it('应用时带每项选中时的 rowVersion 与 addTags', async () => {
    const { onApplied } = renderBar(selection(2));
    await pickTag('Miku');
    fireEvent.click(screen.getByRole('button', { name: '添加「Miku」' }));

    await waitFor(() => expect(mocks.bulkTag).toHaveBeenCalledTimes(1));
    expect(mocks.bulkTag.mock.calls[0]?.[0]).toEqual({
      items: [
        { modelId: 'mdl-0', expectedRowVersion: 10 },
        { modelId: 'mdl-1', expectedRowVersion: 11 },
      ],
      addTags: ['tag-miku'],
    });
    await waitFor(() => expect(onApplied).toHaveBeenCalledWith(2));
  });

  it('超过 100 项按上限切批（服务端不会部分成功）', async () => {
    const { onApplied } = renderBar(selection(150));
    await pickTag('Miku');
    fireEvent.click(screen.getByRole('button', { name: '添加「Miku」' }));

    await waitFor(() => expect(mocks.bulkTag).toHaveBeenCalledTimes(2));
    const first = mocks.bulkTag.mock.calls[0]?.[0] as { items: unknown[] };
    const second = mocks.bulkTag.mock.calls[1]?.[0] as { items: unknown[] };
    expect(first.items).toHaveLength(100);
    expect(second.items).toHaveLength(50);
    await waitFor(() => expect(onApplied).toHaveBeenCalledWith(150));
  });

  it('移除模式发 removeTags', async () => {
    renderBar(selection(1));
    await pickTag('Miku');
    fireEvent.change(screen.getByLabelText('动作'), { target: { value: 'remove' } });
    fireEvent.click(screen.getByRole('button', { name: '移除「Miku」' }));

    await waitFor(() => expect(mocks.bulkTag).toHaveBeenCalledTimes(1));
    expect(mocks.bulkTag.mock.calls[0]?.[0]).toMatchObject({ removeTags: ['tag-miku'] });
  });

  it('412 时不谎报成功，交给调用方刷新', async () => {
    mocks.bulkTag.mockRejectedValue(new ApiError(412, 'PRECONDITION_FAILED', 'stale'));
    const { onApplied, onConflict } = renderBar(selection(3));
    await pickTag('Miku');
    fireEvent.click(screen.getByRole('button', { name: '添加「Miku」' }));

    await waitFor(() => expect(onConflict).toHaveBeenCalledTimes(1));
    expect(onApplied).not.toHaveBeenCalled();
    expect(screen.getByText(/已被他人修改/)).toBeTruthy();
  });
});
