import { describe, expect, it } from 'vitest';

import type { Roulette } from './ir';
import {
  MAX_MENU_DEPTH,
  SLOTS_PER_PAGE,
  initialRouletteState,
  menuPageCount,
  reduce,
  rouletteSlots,
  type RouletteInput,
  type RouletteState,
} from './roulette';

const roulette: Roulette = {
  rootId: 'root',
  menus: [
    {
      id: 'root',
      label: '主菜单',
      items: [
        { label: '挥手', action: { kind: 'play', clipId: 'wave' } },
        { label: '子菜单', action: { kind: 'submenu', menuId: 'sub' } },
        { label: '不支持的按钮', action: { kind: 'unsupported', reasonCode: 'GAME_STATE' } },
        {
          label: '音量',
          action: { kind: 'setting', settingId: 'volume', valueType: 'number', min: 0, max: 10 },
        },
        { label: '缺失动画', action: { kind: 'play', clipId: 'missing' } },
        { label: '返回', action: { kind: 'back' } },
      ],
    },
    {
      id: 'sub',
      label: '子菜单',
      items: [
        { label: '回去', action: { kind: 'back' } },
        { label: '空闲', action: { kind: 'play', clipId: 'idle' } },
      ],
    },
  ],
};

const input: RouletteInput = { roulette, clipIds: ['idle', 'wave'] };

const opened = (): RouletteState => reduce(initialRouletteState(), { type: 'open' }, input);

describe('roulette menu state machine', () => {
  it('opens on the root menu and closes back to idle', () => {
    const state = opened();
    expect(state.open).toBe(true);
    expect(state.path).toEqual(['root']);
    expect(state.focus).toBe(0);

    const closed = reduce(state, { type: 'close' }, input);
    expect(closed.open).toBe(false);
    expect(closed.path).toEqual([]);
  });

  it('cannot open when the model has no roulette', () => {
    const state = reduce(initialRouletteState(), { type: 'open' }, { roulette: null, clipIds: [] });
    expect(state.open).toBe(false);
    expect(state.notice).toEqual({ kind: 'disabled', code: 'MENU_UNAVAILABLE' });
  });

  it('renders a finite page of slots with visible disabled reasons', () => {
    const slots = rouletteSlots(opened(), input);
    expect(slots).toHaveLength(SLOTS_PER_PAGE);
    expect(slots[0]).toMatchObject({ label: '挥手', enabled: true, actionKind: 'play' });
    expect(slots[2]).toMatchObject({
      label: '不支持的按钮',
      enabled: false,
      disabledReason: 'GAME_STATE',
      actionKind: 'unsupported',
    });
    expect(slots[4]).toMatchObject({
      label: '缺失动画',
      enabled: false,
      disabledReason: 'CLIP_MISSING',
    });
    expect(slots[6]).toMatchObject({ actionKind: 'empty', enabled: false, disabledReason: 'EMPTY_SLOT' });
    expect(slots[7]).toMatchObject({ actionKind: 'empty', enabled: false, disabledReason: 'EMPTY_SLOT' });
  });

  it('plays a clip from t=0 and keeps a single active wheel layer', () => {
    let state = opened();
    state = reduce(state, { type: 'activate', index: 0 }, input);
    expect(state.playingClipId).toBe('wave');
    expect(state.notice).toEqual({ kind: 'play', clipId: 'wave' });
    expect(state.path).toEqual(['root']);

    // 进入子菜单后播放另一个动作：单一轮盘层上替换之前的动作。
    state = reduce(state, { type: 'activate', index: 1 }, input);
    state = reduce(state, { type: 'activate', index: 1 }, input);
    expect(state.playingClipId).toBe('idle');
    expect(state.path).toEqual(['root', 'sub']);
  });

  it('refuses a play action whose clip is missing', () => {
    const state = reduce(opened(), { type: 'activate', index: 4 }, input);
    expect(state.playingClipId).toBeNull();
    expect(state.notice).toEqual({ kind: 'disabled', code: 'CLIP_MISSING' });
  });

  it('enters submenus and navigates back to the root before closing', () => {
    let state = reduce(opened(), { type: 'activate', index: 1 }, input);
    expect(state.path).toEqual(['root', 'sub']);
    expect(state.focus).toBe(0);

    state = reduce(state, { type: 'back' }, input);
    expect(state.path).toEqual(['root']);
    expect(state.notice).toMatchObject({ kind: 'back' });

    state = reduce(state, { type: 'back' }, input);
    expect(state.path).toEqual([]);
    expect(state.open).toBe(false);
  });

  it('marks unsupported actions disabled and announces the reason code', () => {
    const state = reduce(opened(), { type: 'activate', index: 2 }, input);
    expect(state.notice).toEqual({ kind: 'unsupported', code: 'GAME_STATE' });
    expect(state.playingClipId).toBeNull();
    expect(state.path).toEqual(['root']);
  });

  it('clamps setting values to the declared range and rejects unknown settings', () => {
    let state = reduce(opened(), { type: 'setting', settingId: 'volume', value: 99 }, input);
    expect(state.settings['volume']).toBe(10);
    state = reduce(state, { type: 'setting', settingId: 'volume', value: -5 }, input);
    expect(state.settings['volume']).toBe(0);

    const unknown = reduce(state, { type: 'setting', settingId: 'nope', value: true }, input);
    expect(unknown.settings).toEqual(state.settings);
    expect(unknown.notice).toEqual({ kind: 'disabled', code: 'SETTING_UNKNOWN' });
  });

  it('moves keyboard focus with wrap-around and clamps direct focus', () => {
    let state = opened();
    state = reduce(state, { type: 'move', delta: -1 }, input);
    expect(state.focus).toBe(SLOTS_PER_PAGE - 1);
    state = reduce(state, { type: 'move', delta: 1 }, input);
    expect(state.focus).toBe(0);
    state = reduce(state, { type: 'focus', index: 99 }, input);
    expect(state.focus).toBe(SLOTS_PER_PAGE - 1);
  });

  it('paginates items beyond one page without losing any slot', () => {
    const many: Roulette = {
      rootId: 'root',
      menus: [
        {
          id: 'root',
          items: Array.from({ length: 10 }, (_, index) => ({
            label: `动作${index}`,
            action: { kind: 'play' as const, clipId: 'idle' },
          })),
        },
      ],
    };
    const manyInput: RouletteInput = { roulette: many, clipIds: ['idle'] };
    let state = reduce(initialRouletteState(), { type: 'open' }, manyInput);
    expect(menuPageCount(state, manyInput)).toBe(2);
    expect(rouletteSlots(state, manyInput).length).toBe(SLOTS_PER_PAGE);

    state = reduce(state, { type: 'page', delta: 1 }, manyInput);
    expect(state.page).toBe(1);
    const secondPage = rouletteSlots(state, manyInput);
    expect(secondPage[0]).toMatchObject({ label: '动作8', enabled: true });
    expect(secondPage[1]).toMatchObject({ label: '动作9', enabled: true });
    expect(secondPage[2]).toMatchObject({ actionKind: 'empty' });

    const clamped = reduce(state, { type: 'page', delta: 1 }, manyInput);
    expect(clamped.page).toBe(1);
  });

  it('honours explicit slot indices from the source order', () => {
    const slotted: Roulette = {
      rootId: 'root',
      menus: [
        {
          id: 'root',
          items: [
            { label: '第三', slot: 2, action: { kind: 'play', clipId: 'idle' } },
            { label: '第一', slot: 0, action: { kind: 'play', clipId: 'idle' } },
            { label: '第二', slot: 1, action: { kind: 'play', clipId: 'idle' } },
          ],
        },
      ],
    };
    const slots = rouletteSlots(reduce(initialRouletteState(), { type: 'open' }, { roulette: slotted, clipIds: ['idle'] }), {
      roulette: slotted,
      clipIds: ['idle'],
    });
    expect(slots.slice(0, 3).map((slot) => slot.label)).toEqual(['第一', '第二', '第三']);
  });

  it('disables submenu items whose target menu is missing', () => {
    const broken: Roulette = {
      rootId: 'root',
      menus: [{ id: 'root', items: [{ label: '坏链', action: { kind: 'submenu', menuId: 'gone' } }] }],
    };
    const slots = rouletteSlots(reduce(initialRouletteState(), { type: 'open' }, { roulette: broken, clipIds: [] }), {
      roulette: broken,
      clipIds: [],
    });
    expect(slots[0]).toMatchObject({ enabled: false, disabledReason: 'MENU_MISSING' });
  });

  it('stops entering submenus at the depth limit instead of recursing without bound', () => {
    const chain: Roulette = {
      rootId: 'm0',
      menus: Array.from({ length: MAX_MENU_DEPTH + 2 }, (_, index) => ({
        id: `m${index}`,
        items:
          index < MAX_MENU_DEPTH + 1
            ? [{ label: `下一层${index}`, action: { kind: 'submenu' as const, menuId: `m${index + 1}` } }]
            : [{ label: '底层', action: { kind: 'play' as const, clipId: 'idle' } }],
      })),
    };
    const chainInput: RouletteInput = { roulette: chain, clipIds: ['idle'] };
    let state = reduce(initialRouletteState(), { type: 'open' }, chainInput);
    for (let depth = 1; depth < MAX_MENU_DEPTH; depth += 1) {
      state = reduce(state, { type: 'activate', index: 0 }, chainInput);
    }
    expect(state.path).toHaveLength(MAX_MENU_DEPTH);
    expect(rouletteSlots(state, chainInput)[0]).toMatchObject({
      enabled: false,
      disabledReason: 'MENU_DEPTH',
    });
    const blocked = reduce(state, { type: 'activate', index: 0 }, chainInput);
    expect(blocked.path).toHaveLength(MAX_MENU_DEPTH);
    expect(blocked.notice).toEqual({ kind: 'disabled', code: 'MENU_DEPTH' });
  });

  it('keeps preview-local settings across close/open', () => {
    let state = reduce(opened(), { type: 'setting', settingId: 'volume', value: 4 }, input);
    state = reduce(state, { type: 'close' }, input);
    state = reduce(state, { type: 'open' }, input);
    expect(state.settings['volume']).toBe(4);
  });
});
