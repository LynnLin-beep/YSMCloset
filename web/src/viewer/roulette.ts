/**
 * 轮盘菜单状态机（纯逻辑，不触碰 DOM / WebGL）。
 *
 * 规则（设计稿 §6）：
 * - 每页有限槽位（SLOTS_PER_PAGE），超出部分分页；空槽显示为不可用。
 * - 动作只有 play / submenu / back / setting / unsupported 五种，
 *   禁用槽位必须给出可见原因码（不静默隐藏）。
 * - 单一轮盘层：新的 play 替换之前的动作；配置只改预览局部状态。
 * - 菜单深度有上限，避免损坏 IR 造成无界递归。
 */

import type { Menu, MenuItem, Roulette, WheelAction } from './ir';

export const SLOTS_PER_PAGE = 8;
export const MAX_MENU_DEPTH = 8;

export type SlotActionKind = 'play' | 'submenu' | 'back' | 'setting' | 'unsupported' | 'empty';

export type RouletteNotice =
  | { readonly kind: 'play'; readonly clipId: string }
  | { readonly kind: 'submenu'; readonly menuId: string }
  | { readonly kind: 'back' }
  | { readonly kind: 'setting'; readonly settingId: string; readonly value: boolean | number }
  | { readonly kind: 'unsupported'; readonly code: string }
  | { readonly kind: 'disabled'; readonly code: string };

export interface RouletteState {
  readonly open: boolean;
  /** 菜单栈，栈顶为当前菜单。 */
  readonly path: readonly string[];
  readonly focus: number;
  readonly page: number;
  /** 轮盘配置只影响预览局部状态，按 settingId 保存。 */
  readonly settings: Readonly<Record<string, boolean | number>>;
  readonly playingClipId: string | null;
  readonly notice: RouletteNotice | null;
}

export interface RouletteInput {
  readonly roulette: Roulette | null;
  readonly clipIds: readonly string[];
}

export type RouletteEvent =
  | { readonly type: 'open' }
  | { readonly type: 'close' }
  | { readonly type: 'focus'; readonly index: number }
  | { readonly type: 'move'; readonly delta: number }
  | { readonly type: 'page'; readonly delta: number }
  | { readonly type: 'activate'; readonly index?: number }
  | { readonly type: 'back' }
  | { readonly type: 'setting'; readonly settingId: string; readonly value: boolean | number };

export interface RouletteSlot {
  /** 当前菜单内的全局槽位序号。 */
  readonly index: number;
  readonly label: string;
  readonly actionKind: SlotActionKind;
  readonly enabled: boolean;
  readonly disabledReason: string | null;
  readonly settingValue?: boolean | number;
}

const EMPTY_SLOT = {
  actionKind: 'empty' as const,
  enabled: false,
  disabledReason: 'EMPTY_SLOT',
};

export function initialRouletteState(): RouletteState {
  return {
    open: false,
    path: [],
    focus: 0,
    page: 0,
    settings: {},
    playingClipId: null,
    notice: null,
  };
}

function findMenu(roulette: Roulette | null, id: string | undefined): Menu | null {
  if (!roulette || id === undefined) {
    return null;
  }
  return roulette.menus.find((menu) => menu.id === id) ?? null;
}

export function currentMenu(state: RouletteState, input: RouletteInput): Menu | null {
  if (!state.open) {
    return null;
  }
  return findMenu(input.roulette, state.path[state.path.length - 1]);
}

/** 稳定排序：显式 slot 优先，否则沿用源顺序。 */
function orderItems(items: readonly MenuItem[]): readonly MenuItem[] {
  return items
    .map((item, sourceIndex) => ({ item, key: item.slot ?? sourceIndex, sourceIndex }))
    .sort((a, b) => a.key - b.key || a.sourceIndex - b.sourceIndex)
    .map((entry) => entry.item);
}

export function menuPageCount(state: RouletteState, input: RouletteInput): number {
  const menu = currentMenu(state, input);
  if (!menu) {
    return 1;
  }
  return Math.max(1, Math.ceil(menu.items.length / SLOTS_PER_PAGE));
}

function isClipKnown(action: Extract<WheelAction, { kind: 'play' }>, clipIds: readonly string[]): boolean {
  return clipIds.includes(action.clipId);
}

function settingsDefault(action: Extract<WheelAction, { kind: 'setting' }>): boolean | number {
  if (action.valueType === 'number') {
    return action.min ?? 0;
  }
  return false;
}

function evaluate(
  state: RouletteState,
  input: RouletteInput,
  item: MenuItem,
  index: number,
): RouletteSlot {
  const action = item.action;
  switch (action.kind) {
    case 'play': {
      const enabled = isClipKnown(action, input.clipIds);
      return {
        index,
        label: item.label,
        actionKind: 'play',
        enabled,
        disabledReason: enabled ? null : 'CLIP_MISSING',
      };
    }
    case 'submenu': {
      const target = findMenu(input.roulette, action.menuId);
      const depthExceeded = state.path.length >= MAX_MENU_DEPTH;
      const enabled = target !== null && !depthExceeded;
      return {
        index,
        label: item.label,
        actionKind: 'submenu',
        enabled,
        disabledReason: depthExceeded ? 'MENU_DEPTH' : target === null ? 'MENU_MISSING' : null,
      };
    }
    case 'back':
      return { index, label: item.label, actionKind: 'back', enabled: true, disabledReason: null };
    case 'setting': {
      const stored = state.settings[action.settingId];
      return {
        index,
        label: item.label,
        actionKind: 'setting',
        enabled: true,
        disabledReason: null,
        settingValue: stored ?? settingsDefault(action),
      };
    }
    case 'unsupported':
      return {
        index,
        label: item.label,
        actionKind: 'unsupported',
        enabled: false,
        disabledReason: action.reasonCode,
      };
    default:
      return { index, label: item.label, actionKind: 'empty', enabled: false, disabledReason: 'UNKNOWN_ACTION' };
  }
}

/** 当前页固定数量的槽位（不足补空槽）。 */
export function rouletteSlots(state: RouletteState, input: RouletteInput): RouletteSlot[] {
  const menu = currentMenu(state, input);
  const ordered = menu ? orderItems(menu.items) : [];
  const start = state.page * SLOTS_PER_PAGE;
  const slots: RouletteSlot[] = [];
  for (let offset = 0; offset < SLOTS_PER_PAGE; offset += 1) {
    const item = ordered[start + offset];
    if (!item) {
      slots.push({ index: start + offset, label: '', ...EMPTY_SLOT });
      continue;
    }
    slots.push(evaluate(state, input, item, start + offset));
  }
  return slots;
}

function clamp(value: number, min: number | undefined, max: number | undefined): number {
  let result = value;
  if (min !== undefined && result < min) {
    result = min;
  }
  if (max !== undefined && result > max) {
    result = max;
  }
  return result;
}

function closeKeepingSettings(state: RouletteState, notice: RouletteNotice | null): RouletteState {
  return { ...state, open: false, path: [], focus: 0, page: 0, notice };
}

function goBack(state: RouletteState): RouletteState {
  if (state.path.length <= 1) {
    return closeKeepingSettings(state, { kind: 'back' });
  }
  return {
    ...state,
    path: state.path.slice(0, -1),
    focus: 0,
    page: 0,
    notice: { kind: 'back' },
  };
}

export function reduce(state: RouletteState, event: RouletteEvent, input: RouletteInput): RouletteState {
  switch (event.type) {
    case 'open': {
      const root = findMenu(input.roulette, input.roulette?.rootId);
      if (!root) {
        return { ...state, notice: { kind: 'disabled', code: 'MENU_UNAVAILABLE' } };
      }
      return { ...state, open: true, path: [root.id], focus: 0, page: 0, notice: null };
    }
    case 'close':
      return closeKeepingSettings(state, null);
    case 'focus':
      return {
        ...state,
        focus: clamp(Math.trunc(event.index), 0, SLOTS_PER_PAGE - 1),
      };
    case 'move': {
      const next = (state.focus + Math.trunc(event.delta)) % SLOTS_PER_PAGE;
      return { ...state, focus: (next + SLOTS_PER_PAGE) % SLOTS_PER_PAGE };
    }
    case 'page': {
      const pages = menuPageCount(state, input);
      return { ...state, page: clamp(state.page + Math.trunc(event.delta), 0, pages - 1), focus: 0 };
    }
    case 'back':
      return goBack(state);
    case 'setting':
      return applySetting(state, event.settingId, event.value, input);
    case 'activate': {
      if (!state.open) {
        return { ...state, notice: { kind: 'disabled', code: 'MENU_CLOSED' } };
      }
      const index = clamp(Math.trunc(event.index ?? state.focus), 0, SLOTS_PER_PAGE - 1);
      const slot = rouletteSlots(state, input)[index];
      if (!slot) {
        return { ...state, notice: { kind: 'disabled', code: 'EMPTY_SLOT' } };
      }
      if (!slot.enabled) {
        const code = slot.disabledReason ?? 'DISABLED';
        const kind = slot.actionKind === 'unsupported' ? ('unsupported' as const) : ('disabled' as const);
        return { ...state, notice: { kind, code } };
      }
      const menu = currentMenu(state, input);
      const item = menu ? orderItems(menu.items)[slot.index] : undefined;
      const action = item?.action;
      if (!action) {
        return { ...state, notice: { kind: 'disabled', code: 'EMPTY_SLOT' } };
      }
      switch (action.kind) {
        case 'play':
          return {
            ...state,
            playingClipId: action.clipId,
            notice: { kind: 'play', clipId: action.clipId },
          };
        case 'submenu':
          return {
            ...state,
            path: [...state.path, action.menuId],
            focus: 0,
            page: 0,
            notice: { kind: 'submenu', menuId: action.menuId },
          };
        case 'back':
          return goBack(state);
        case 'setting': {
          const stored = state.settings[action.settingId] ?? settingsDefault(action);
          return {
            ...state,
            notice: { kind: 'setting', settingId: action.settingId, value: stored },
          };
        }
        case 'unsupported':
          return { ...state, notice: { kind: 'unsupported', code: action.reasonCode } };
        default:
          return { ...state, notice: { kind: 'disabled', code: 'UNKNOWN_ACTION' } };
      }
    }
    default:
      return state;
  }
}

function applySetting(
  state: RouletteState,
  settingId: string,
  value: boolean | number,
  input: RouletteInput,
): RouletteState {
  const menu = currentMenu(state, input);
  const item = menu
    ? orderItems(menu.items).find(
        (candidate) => candidate.action.kind === 'setting' && candidate.action.settingId === settingId,
      )
    : undefined;
  if (!item || item.action.kind !== 'setting') {
    return { ...state, notice: { kind: 'disabled', code: 'SETTING_UNKNOWN' } };
  }
  const action = item.action;
  let next: boolean | number;
  if (action.valueType === 'number') {
    const numeric = typeof value === 'number' ? value : Number(value);
    next = clamp(Number.isFinite(numeric) ? numeric : (action.min ?? 0), action.min, action.max);
  } else {
    next = Boolean(value);
  }
  return {
    ...state,
    settings: { ...state.settings, [settingId]: next },
    notice: { kind: 'setting', settingId, value: next },
  };
}
