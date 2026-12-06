/**
 * 播放控制的纯算术。这些值会直接进 DOM 的`value` 属性与文案，
 * 一个越界就会让滑杆看起来"卡在最右端"或显示负时间。
 */

import { describe, expect, it } from 'vitest';

import { clampPosition, countAudioEvents, formatPosition } from './playback';

describe('formatPosition', () => {
  it('两位小数并带单位', () => {
    expect(formatPosition(1.2, 2)).toBe('1.20 / 2.00 s');
  });

  it('把越界的时间夹回区间（hold 模式停在末帧、或读数是 NaN）', () => {
    expect(formatPosition(5, 2)).toBe('2.00 / 2.00 s');
    expect(formatPosition(-1, 2)).toBe('0.00 / 2.00 s');
    expect(formatPosition(Number.NaN, 2)).toBe('0.00 / 2.00 s');
    expect(formatPosition(1, Number.POSITIVE_INFINITY)).toBe('0.00 / 0.00 s');
  });
});

describe('clampPosition', () => {
  it('夹到 [0, duration]', () => {
    expect(clampPosition(1.5, 2)).toBe(1.5);
    expect(clampPosition(9, 2)).toBe(2);
    expect(clampPosition(-9, 2)).toBe(0);
  });

  it('duration 非法时一律 0（滑杆最大值是 0，不能给它一个更大的 value）', () => {
    expect(clampPosition(1, 0)).toBe(0);
    expect(clampPosition(1, Number.NaN)).toBe(0);
    expect(clampPosition(Number.NaN, 2)).toBe(0);
  });
});

describe('countAudioEvents', () => {
  it('只数 sound 事件（particle/unsupported 不算）', () => {
    const count = countAudioEvents([
      { events: [{ kind: 'sound' }, { kind: 'particle' }] },
      { events: [{ kind: 'sound' }, { kind: 'unsupported' }] },
    ]);
    expect(count).toBe(2);
  });

  it('没有事件时是 0', () => {
    expect(countAudioEvents([])).toBe(0);
    expect(countAudioEvents([{ events: [] }])).toBe(0);
  });
});
