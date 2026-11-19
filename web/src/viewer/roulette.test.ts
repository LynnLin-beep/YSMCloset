import { describe, expect, it } from 'vitest';

import type { Roulette } from './ir';
import {
  MAX_MENU_TRAIL_LENGTH,
  MAX_SUBMENU_DEPTH,
  SLOTS_PER_PAGE,
  collectSettingSpecs,
  initialRouletteState,
  menuPageCount,
  menuTrail,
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
        // 同一个 settingId 在子菜单重复出现：状态共享。
        {
          label: '音量（子菜单）',
          action: { kind: 'setting', settingId: 'volume', valueType: 'number', min: 0, max: 10 },
        },
      ],
    },
  ],
};

const input: RouletteInput = { roulette, clipIds: ['idle', 'wave'] };

const opened = (source: RouletteInput = input): RouletteState =>
  reduce(initialRouletteState(), { type: 'open' }, source);

const activate = (state: RouletteState, index: number, source: RouletteInput = input): RouletteState =>
  reduce(state, { type: 'activate', index }, source);

const slotOf = (state: RouletteState, index: number, source: RouletteInput = input) =>
  rouletteSlots(state, source)[index];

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
      reasonCode: 'GAME_STATE',
      actionKind: 'unsupported',
    });
    expect(slots[4]).toMatchObject({
      label: '缺失动画',
      enabled: false,
      reasonCode: 'CLIP_MISSING',
    });
    // 根菜单的 back 仍然展示，但标记为不可用并给出原因。
    expect(slots[5]).toMatchObject({ actionKind: 'back', enabled: false, reasonCode: 'BACK_AT_ROOT' });
    expect(slots[6]).toMatchObject({ actionKind: 'empty', enabled: false, reasonCode: 'EMPTY_SLOT' });
    expect(slots[7]).toMatchObject({ actionKind: 'empty', reasonCode: 'EMPTY_SLOT' });
  });

  it('plays a clip from t=0 and keeps a single active wheel layer', () => {
    let state = opened();
    state = activate(state, 0);
    expect(state.playingClipId).toBe('wave');
    expect(state.notice).toEqual({ kind: 'play', clipId: 'wave' });
    expect(state.path).toEqual(['root']);

    // 进入子菜单后播放另一个动作：单一轮盘层上替换之前的动作。
    state = activate(state, 1);
    state = activate(state, 1);
    expect(state.playingClipId).toBe('idle');
    expect(state.path).toEqual(['root', 'sub']);
  });

  it('refuses a play action whose clip is missing', () => {
    const state = activate(opened(), 4);
    expect(state.playingClipId).toBeNull();
    expect(state.notice).toEqual({ kind: 'disabled', code: 'CLIP_MISSING' });
  });

  it('enters submenus and returns one level with back', () => {
    let state = activate(opened(), 1);
    expect(state.path).toEqual(['root', 'sub']);
    expect(state.focus).toBe(0);
    // 子菜单里的 back 槽位可用。
    expect(slotOf(state, 0)).toMatchObject({ actionKind: 'back', enabled: true, reasonCode: null });

    state = reduce(state, { type: 'back' }, input);
    expect(state.path).toEqual(['root']);
    expect(state.notice).toMatchObject({ kind: 'back' });
    expect(state.open).toBe(true);
  });

  it('treats back on the root menu as a no-op that keeps the menu open', () => {
    const rooted = opened();

    // 事件形式的 back：根菜单保持原状，只提示已在根菜单。
    const viaEvent = reduce(rooted, { type: 'back' }, input);
    expect(viaEvent.open).toBe(true);
    expect(viaEvent.path).toEqual(['root']);
    expect(viaEvent.notice).toEqual({ kind: 'back', atRoot: true });

    // 槽位形式的 back：不可用，不关闭菜单。
    const viaSlot = activate(rooted, 5);
    expect(viaSlot.open).toBe(true);
    expect(viaSlot.path).toEqual(['root']);
    expect(viaSlot.notice).toEqual({ kind: 'disabled', code: 'BACK_AT_ROOT' });
  });

  it('marks unsupported actions disabled and exposes the upstream reason code', () => {
    const slot = slotOf(opened(), 2);
    expect(slot).toMatchObject({ actionKind: 'unsupported', enabled: false, reasonCode: 'GAME_STATE' });

    const state = activate(opened(), 2);
    expect(state.notice).toEqual({ kind: 'unsupported', code: 'GAME_STATE' });
    expect(state.playingClipId).toBeNull();
    expect(state.path).toEqual(['root']);
  });

  it('clamps number settings to the declared range and rejects unknown settings', () => {
    let state = reduce(opened(), { type: 'setting', settingId: 'volume', value: 99 }, input);
    expect(state.settings['volume']).toBe(10);
    state = reduce(state, { type: 'setting', settingId: 'volume', value: -5 }, input);
    expect(state.settings['volume']).toBe(0);
    state = reduce(state, { type: 'setting', settingId: 'volume', value: Number.NaN }, input);
    expect(state.settings['volume']).toBe(0);

    const unknown = reduce(state, { type: 'setting', settingId: 'nope', value: true }, input);
    expect(unknown.settings).toEqual(state.settings);
    expect(unknown.notice).toEqual({ kind: 'disabled', code: 'SETTING_UNKNOWN' });
  });

  it('toggles boolean settings and shares state across menus', () => {
    const boolRoulette: Roulette = {
      rootId: 'root',
      menus: [
        {
          id: 'root',
          label: '主菜单',
          items: [
            { label: '跟随', action: { kind: 'setting', settingId: 'follow', valueType: 'bool' } },
            { label: '进入子菜单', action: { kind: 'submenu', menuId: 'sub' } },
          ],
        },
        {
          id: 'sub',
          label: '子菜单',
          items: [{ label: '跟随（子菜单）', action: { kind: 'setting', settingId: 'follow', valueType: 'bool' } }],
        },
      ],
    };
    const boolInput: RouletteInput = { roulette: boolRoulette, clipIds: [] };

    let state = opened(boolInput);
    expect(slotOf(state, 0, boolInput)?.settingValue).toBe(false);

    // 省略 value 表示取反。
    state = reduce(state, { type: 'setting', settingId: 'follow' }, boolInput);
    expect(state.settings['follow']).toBe(true);
    expect(slotOf(state, 0, boolInput)?.settingValue).toBe(true);

    // 进入子菜单：同一个 settingId 读到同一份状态。
    state = activate(state, 1, boolInput);
    expect(state.path).toEqual(['root', 'sub']);
    expect(slotOf(state, 0, boolInput)?.settingValue).toBe(true);

    // 在子菜单切换后回到根菜单，状态仍然共享。
    state = reduce(state, { type: 'setting', settingId: 'follow' }, boolInput);
    expect(state.settings['follow']).toBe(false);
    state = reduce(state, { type: 'back' }, boolInput);
    expect(slotOf(state, 0, boolInput)?.settingValue).toBe(false);

    // 显式 value 仍然可用，且不修改旧状态对象（纯函数）。
    const before = state;
    const explicit = reduce(state, { type: 'setting', settingId: 'follow', value: true }, boolInput);
    expect(explicit.settings['follow']).toBe(true);
    expect(before.settings).toEqual({ follow: false });
    expect(state.settings['follow']).toBe(false);
  });

  it('exposes setting specs collected across menus, merging duplicates', () => {
    const specs = collectSettingSpecs(roulette);
    expect(specs.get('volume')).toEqual({ settingId: 'volume', valueType: 'number', min: 0, max: 10 });

    const implicitThenExplicit: Roulette = {
      rootId: 'root',
      menus: [
        {
          id: 'root',
          items: [
            { label: '模糊', action: { kind: 'setting', settingId: 'mix' } },
            { label: '精确', action: { kind: 'setting', settingId: 'mix', valueType: 'number', min: -2, max: 2 } },
          ],
        },
      ],
    };
    expect(collectSettingSpecs(implicitThenExplicit).get('mix')).toEqual({
      settingId: 'mix',
      valueType: 'number',
      min: -2,
      max: 2,
    });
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
    const slottedInput: RouletteInput = { roulette: slotted, clipIds: ['idle'] };
    const slots = rouletteSlots(opened(slottedInput), slottedInput);
    expect(slots.slice(0, 3).map((slot) => slot.label)).toEqual(['第一', '第二', '第三']);
  });

  it('disables submenu items whose target menu is missing', () => {
    const broken: Roulette = {
      rootId: 'root',
      menus: [{ id: 'root', items: [{ label: '坏链', action: { kind: 'submenu', menuId: 'gone' } }] }],
    };
    const brokenInput: RouletteInput = { roulette: broken, clipIds: [] };
    const slots = rouletteSlots(opened(brokenInput), brokenInput);
    expect(slots[0]).toMatchObject({ enabled: false, reasonCode: 'MENU_MISSING' });
  });

  it('allows submenus up to the backend depth (path length 4) and rejects the next level', () => {
    // 与后端 formats.MaxRouletteDepth 口径一致：根菜单深度 0，最多再嵌 3 层。
    expect(MAX_SUBMENU_DEPTH).toBe(3);
    expect(MAX_MENU_TRAIL_LENGTH).toBe(4);

    const chain: Roulette = {
      rootId: 'm0',
      menus: Array.from({ length: MAX_MENU_TRAIL_LENGTH + 2 }, (_, index) => ({
        id: `m${index}`,
        items:
          index < MAX_MENU_TRAIL_LENGTH
            ? [{ label: `下一层${index}`, action: { kind: 'submenu' as const, menuId: `m${index + 1}` } }]
            : [{ label: '底层', action: { kind: 'play' as const, clipId: 'idle' } }],
      })),
    };
    const chainInput: RouletteInput = { roulette: chain, clipIds: ['idle'] };

    // 从根菜单（深度 0）进入两层：深度 2，仍然可以继续进入。
    let state = reduce(initialRouletteState(), { type: 'open' }, chainInput);
    state = activate(state, 0, chainInput);
    state = activate(state, 0, chainInput);
    expect(state.path).toEqual(['m0', 'm1', 'm2']);
    expect(slotOf(state, 0, chainInput)).toMatchObject({ enabled: true, reasonCode: null });

    // 第 3 层子菜单是后端允许的最大深度（path 长度 4）。
    state = activate(state, 0, chainInput);
    expect(state.path).toHaveLength(MAX_MENU_TRAIL_LENGTH);
    expect(state.path).toEqual(['m0', 'm1', 'm2', 'm3']);
    expect(state.notice).toMatchObject({ kind: 'submenu' });

    // 深度 3 的菜单里的 submenu 槽位被拒，并给出 MENU_DEPTH 原因。
    expect(slotOf(state, 0, chainInput)).toMatchObject({
      enabled: false,
      reasonCode: 'MENU_DEPTH',
    });
    const blocked = activate(state, 0, chainInput);
    expect(blocked.path).toHaveLength(MAX_MENU_TRAIL_LENGTH);
    expect(blocked.notice).toEqual({ kind: 'disabled', code: 'MENU_DEPTH' });

    // 深度 3 的子菜单仍然可以正常回退。
    const back = reduce(blocked, { type: 'back' }, chainInput);
    expect(back.path).toEqual(['m0', 'm1', 'm2']);
    expect(back.notice).toMatchObject({ kind: 'back' });
  });

  it('reports the readable submenu trail for breadcrumbs', () => {
    let state = opened();
    expect(menuTrail(state, input)).toEqual([{ id: 'root', label: '主菜单' }]);

    state = activate(state, 1);
    expect(menuTrail(state, input)).toEqual([
      { id: 'root', label: '主菜单' },
      { id: 'sub', label: '子菜单' },
    ]);

    // 关闭后没有路径。
    expect(menuTrail(reduce(state, { type: 'close' }, input), input)).toEqual([]);
  });

  it('keeps preview-local settings across close/open for the same model', () => {
    const modelInput: RouletteInput = { ...input, modelKey: 'model-a' };
    let state = reduce(opened(modelInput), { type: 'setting', settingId: 'volume', value: 4 }, modelInput);
    state = reduce(state, { type: 'close' }, modelInput);
    state = reduce(state, { type: 'open' }, modelInput);
    expect(state.settings['volume']).toBe(4);
  });

  it('clears settings when the model changes, but not when navigating back', () => {
    const modelA: RouletteInput = { ...input, modelKey: 'model-a' };
    const modelB: RouletteInput = { ...input, modelKey: 'model-b' };

    let state = reduce(opened(modelA), { type: 'setting', settingId: 'volume', value: 7 }, modelA);
    state = activate(state, 1, modelA);
    state = reduce(state, { type: 'back' }, modelA);
    expect(state.settings['volume']).toBe(7);

    // 换模型：关闭后重新打开，配置清空。
    state = reduce(state, { type: 'close' }, modelA);
    state = reduce(state, { type: 'open' }, modelB);
    expect(state.settings).toEqual({});
    expect(state.modelKey).toBe('model-b');
    expect(state.playingClipId).toBeNull();

    // 显式 reset 同样清空。
    const withSettings = reduce(state, { type: 'setting', settingId: 'volume', value: 3 }, modelB);
    const reset = reduce(withSettings, { type: 'reset' }, modelB);
    expect(reset.settings).toEqual({});
    expect(reset.open).toBe(false);
    expect(reset.path).toEqual([]);
  });
});
