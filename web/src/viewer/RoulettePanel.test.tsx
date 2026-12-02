// @vitest-environment jsdom
/**
 * 轮盘面板的**接线**回归测试。
 *
 * 状态机（roulette.ts）本身一直是对的：activate 会把下标夹到当页范围。逃逸的 bug 在
 * 面板这一层——它把**全局**槽位号（第 2 页是 8..15）传给了 activate，而状态机期望页内
 * 下标，于是所有 ≥8 的下标都被夹成 7：翻到第 2 页后点任何槽都只会激活本页第 8 个槽
 * （或空槽什么都不播）。纯函数测试抓不到这个，只有真渲染 + 真点击才看得见。
 */

import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';

import type { Roulette } from './ir';
import { RoulettePanel } from './RoulettePanel';

afterEach(cleanup);

// 10 个动作：一页 8 个，第二页只有第 9、10 个（动作8 / 动作9）。
// clipId 各不相同，这样断言"播了哪一个"不会含糊。
const clipIds = Array.from({ length: 10 }, (_, index) => `c${index}`);
const roulette: Roulette = {
  rootId: 'root',
  menus: [
    {
      id: 'root',
      label: '根菜单',
      items: clipIds.map((clipId, index) => ({
        label: `动作${index}`,
        action: { kind: 'play' as const, clipId },
      })),
    },
  ],
};

function renderPanel(): ReturnType<typeof vi.fn> {
  const onPlay = vi.fn();
  render(<RoulettePanel roulette={roulette} clipIds={clipIds} onPlay={onPlay} />);
  fireEvent.click(screen.getByRole('button', { name: '打开轮盘' }));
  fireEvent.click(screen.getByRole('button', { name: '下一页' }));
  return onPlay;
}

describe('RoulettePanel 分页后的激活', () => {
  it('第 2 页点第 1 个槽播放第 9 个动作，而不是第 8 个槽', () => {
    const onPlay = renderPanel();
    fireEvent.click(screen.getByRole('button', { name: /动作8/ }));
    expect(onPlay).toHaveBeenCalledTimes(1);
    expect(onPlay).toHaveBeenCalledWith('c8');
  });

  it('第 2 页点第 2 个槽播放第 10 个动作', () => {
    const onPlay = renderPanel();
    fireEvent.click(screen.getByRole('button', { name: /动作9/ }));
    expect(onPlay).toHaveBeenCalledWith('c9');
  });

  it('第 2 页的空槽被点时不播放（页码下标的空槽才该是空槽）', () => {
    const onPlay = renderPanel();
    // 第 2 页只有 2 个动作，其余 6 个是空槽；点第 3 个（页内下标 2）。
    const empties = screen.getAllByRole('button', { name: /空槽/ });
    expect(empties.length).toBeGreaterThan(0);
    const firstEmpty = empties[0];
    if (firstEmpty === undefined) {
      throw new Error('第 2 页应当有空槽');
    }
    fireEvent.click(firstEmpty);
    expect(onPlay).not.toHaveBeenCalled();
  });
});
