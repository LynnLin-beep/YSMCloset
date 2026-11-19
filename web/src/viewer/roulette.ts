/**
 * 轮盘菜单状态机（纯逻辑，不触碰 DOM / WebGL）。
 *
 * 规则（设计稿 §6）：
 * - 每页有限槽位（SLOTS_PER_PAGE），超出部分分页；空槽显示为不可用。
 * - 动作只有 play / submenu / back / setting / unsupported 五种，
 *   禁用槽位必须给出可见原因码（不静默隐藏）。
 * - back 回退一层；根菜单的 back 是无操作（保持菜单打开）。
 * - setting 只改预览局部状态：布尔取反、数值按 min/max 夹紧；
 *   同一 settingId 在任意菜单出现多次都共享同一份状态。
 * - 配置按模型隔离：切换模型清空，同一模型内回退/关闭不清空。
 * - 菜单深度有上限（与后端 formats.MaxRouletteDepth 一致），避免损坏 IR 造成无界递归。
 */

import type { Menu, MenuItem, Roulette, WheelAction } from './ir';

export const SLOTS_PER_PAGE = 8;
/**
 * 子菜单最大深度，与后端 internal/formats/types.go 的 `MaxRouletteDepth = 3` 对齐：
 * 根菜单是深度 0，最多再嵌 3 层子菜单。
 * 因此可达的菜单栈（path）长度最多为 `MAX_SUBMENU_DEPTH + 1`（含根菜单）。
 */
export const MAX_SUBMENU_DEPTH = 3;
/** 可达菜单栈长度上限（根菜单 + MAX_SUBMENU_DEPTH 层子菜单）。 */
export const MAX_MENU_TRAIL_LENGTH = MAX_SUBMENU_DEPTH + 1;

export type SlotActionKind = 'play' | 'submenu' | 'back' | 'setting' | 'unsupported' | 'empty';

export type RouletteNotice =
  | { readonly kind: 'play'; readonly clipId: string }
  | { readonly kind: 'submenu'; readonly menuId: string }
  /** atRoot：根菜单上的 back 没有可回退的层级。 */
  | { readonly kind: 'back'; readonly atRoot?: boolean }
  | { readonly kind: 'setting'; readonly settingId: string; readonly value: boolean | number }
  | { readonly kind: 'unsupported'; readonly code: string }
  | { readonly kind: 'disabled'; readonly code: string };

/** 配置项的声明（跨菜单按 settingId 合并，首个别名/范围补齐后固定）。 */
export interface SettingSpec {
  readonly settingId: string;
  readonly valueType: 'bool' | 'number';
  readonly min?: number;
  readonly max?: number;
}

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
  /** 当前模型标识；变化时清空配置，保证不同模型不串味。 */
  readonly modelKey: string | null;
}

export interface RouletteInput {
  readonly roulette: Roulette | null;
  readonly clipIds: readonly string[];
  /** 当前模型标识（通常是 modelId）。缺省视为同一模型。 */
  readonly modelKey?: string | null;
}

export type RouletteEvent =
  | { readonly type: 'open' }
  | { readonly type: 'close' }
  | { readonly type: 'reset' }
  | { readonly type: 'focus'; readonly index: number }
  | { readonly type: 'move'; readonly delta: number }
  | { readonly type: 'page'; readonly delta: number }
  | { readonly type: 'activate'; readonly index?: number }
  | { readonly type: 'back' }
  /** 省略 value 时：布尔取反；数值保持原值。 */
  | { readonly type: 'setting'; readonly settingId: string; readonly value?: boolean | number };

export interface RouletteSlot {
  /** 当前菜单内的全局槽位序号。 */
  readonly index: number;
  readonly label: string;
  readonly actionKind: SlotActionKind;
  readonly enabled: boolean;
  /** 不可用/不可点击的原因码；unsupported 时是上游给出的 reasonCode。 */
  readonly reasonCode: string | null;
  /** setting 槽位的当前值（bool 或 number），供 UI 渲染开关/数字输入。 */
  readonly settingValue?: boolean | number;
  /** setting 槽位的声明，供 UI 渲染 min/max 与类型。 */
  readonly settingSpec?: SettingSpec;
}

/** 面包屑条目：菜单 ID + 可读标题。 */
export interface RouletteCrumb {
  readonly id: string;
  readonly label: string;
}

export function initialRouletteState(): RouletteState {
  return {
    open: false,
    path: [],
    focus: 0,
    page: 0,
    settings: {},
    playingClipId: null,
    notice: null,
    modelKey: null,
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

/** 当前子菜单路径（面包屑），根菜单只有一项；关闭时为空。 */
export function menuTrail(state: RouletteState, input: RouletteInput): readonly RouletteCrumb[] {
  if (!state.open) {
    return [];
  }
  return state.path.map((id) => {
    const menu = findMenu(input.roulette, id);
    return { id, label: menu?.label ?? id };
  });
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

function actionSpec(action: Extract<WheelAction, { kind: 'setting' }>): SettingSpec {
  return {
    settingId: action.settingId,
    valueType: action.valueType ?? 'bool',
    ...(action.min !== undefined ? { min: action.min } : {}),
    ...(action.max !== undefined ? { max: action.max } : {}),
  };
}

function mergeSpec(previous: SettingSpec, action: Extract<WheelAction, { kind: 'setting' }>): SettingSpec {
  const valueType =
    previous.valueType === 'bool' && action.valueType === 'number' ? 'number' : previous.valueType;
  const min = previous.min ?? action.min;
  const max = previous.max ?? action.max;
  return {
    settingId: previous.settingId,
    valueType,
    ...(min !== undefined ? { min } : {}),
    ...(max !== undefined ? { max } : {}),
  };
}

/**
 * 收集所有菜单里出现过的配置项声明。
 * 同一 settingId 出现多次时合并：显式的 number 类型会覆盖隐式的 bool 默认，
 * 先出现的 min/max 优先，缺失的一侧由后续声明补齐。
 */
export function collectSettingSpecs(roulette: Roulette | null): ReadonlyMap<string, SettingSpec> {
  const specs = new Map<string, SettingSpec>();
  if (!roulette) {
    return specs;
  }
  for (const menu of roulette.menus) {
    for (const item of menu.items) {
      const action = item.action;
      if (action.kind !== 'setting') {
        continue;
      }
      const previous = specs.get(action.settingId);
      specs.set(action.settingId, previous ? mergeSpec(previous, action) : actionSpec(action));
    }
  }
  return specs;
}

export function settingDefault(spec: SettingSpec): boolean | number {
  return spec.valueType === 'number' ? (spec.min ?? 0) : false;
}

/** 读取配置当前值；类型不匹配（例如换模型残留）时回落到默认值。 */
export function readSettingValue(
  settings: Readonly<Record<string, boolean | number>>,
  spec: SettingSpec,
): boolean | number {
  const stored = settings[spec.settingId];
  if (spec.valueType === 'number') {
    return typeof stored === 'number' && Number.isFinite(stored)
      ? clamp(stored, spec.min, spec.max)
      : settingDefault(spec);
  }
  return typeof stored === 'boolean' ? stored : false;
}

/**
 * 当前菜单是否已达到子菜单深度上限（再进入就会超限）。
 * 根菜单 path 长度 1、深度 0；深度 3 的菜单 path 长度 4，仍可展示但不能再进子菜单。
 */
function submenuDepthExceeded(state: RouletteState): boolean {
  return state.path.length - 1 >= MAX_SUBMENU_DEPTH;
}

function evaluate(
  state: RouletteState,
  input: RouletteInput,
  item: MenuItem,
  index: number,
  specs: ReadonlyMap<string, SettingSpec>,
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
        reasonCode: enabled ? null : 'CLIP_MISSING',
      };
    }
    case 'submenu': {
      const target = findMenu(input.roulette, action.menuId);
      const depthExceeded = submenuDepthExceeded(state);
      const enabled = target !== null && !depthExceeded;
      return {
        index,
        label: item.label,
        actionKind: 'submenu',
        enabled,
        reasonCode: depthExceeded ? 'MENU_DEPTH' : target === null ? 'MENU_MISSING' : null,
      };
    }
    case 'back': {
      const atRoot = state.path.length <= 1;
      return {
        index,
        label: item.label,
        actionKind: 'back',
        enabled: !atRoot,
        reasonCode: atRoot ? 'BACK_AT_ROOT' : null,
      };
    }
    case 'setting': {
      const spec = specs.get(action.settingId) ?? actionSpec(action);
      return {
        index,
        label: item.label,
        actionKind: 'setting',
        enabled: true,
        reasonCode: null,
        settingValue: readSettingValue(state.settings, spec),
        settingSpec: spec,
      };
    }
    case 'unsupported':
      return {
        index,
        label: item.label,
        actionKind: 'unsupported',
        enabled: false,
        reasonCode: action.reasonCode,
      };
    default:
      return {
        index,
        label: item.label,
        actionKind: 'empty',
        enabled: false,
        reasonCode: 'UNKNOWN_ACTION',
      };
  }
}

const EMPTY_SLOT = {
  actionKind: 'empty' as const,
  enabled: false,
  reasonCode: 'EMPTY_SLOT' as const,
};

/** 当前页固定数量的槽位（不足补空槽）。 */
export function rouletteSlots(state: RouletteState, input: RouletteInput): RouletteSlot[] {
  const menu = currentMenu(state, input);
  const ordered = menu ? orderItems(menu.items) : [];
  const specs = collectSettingSpecs(input.roulette);
  const start = state.page * SLOTS_PER_PAGE;
  const slots: RouletteSlot[] = [];
  for (let offset = 0; offset < SLOTS_PER_PAGE; offset += 1) {
    const item = ordered[start + offset];
    if (!item) {
      slots.push({ index: start + offset, label: '', ...EMPTY_SLOT });
      continue;
    }
    slots.push(evaluate(state, input, item, start + offset, specs));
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
    // 根菜单（或菜单已关闭）没有可回退的层级：保持原状，只提示原因。
    return { ...state, notice: { kind: 'back', atRoot: true } };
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
      const modelKey = input.modelKey ?? null;
      // 换模型：配置与播放状态都不带过去；同一模型重复打开则保留。
      const switched = state.modelKey !== modelKey;
      return {
        ...state,
        open: true,
        path: [root.id],
        focus: 0,
        page: 0,
        modelKey,
        settings: switched ? {} : state.settings,
        playingClipId: switched ? null : state.playingClipId,
        notice: null,
      };
    }
    case 'close':
      return closeKeepingSettings(state, null);
    case 'reset':
      return { ...initialRouletteState(), modelKey: input.modelKey ?? null };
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
        const code = slot.reasonCode ?? 'DISABLED';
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
        case 'submenu': {
          if (submenuDepthExceeded(state)) {
            return { ...state, notice: { kind: 'disabled', code: 'MENU_DEPTH' } };
          }
          return {
            ...state,
            path: [...state.path, action.menuId],
            focus: 0,
            page: 0,
            notice: { kind: 'submenu', menuId: action.menuId },
          };
        }
        case 'back':
          return goBack(state);
        case 'setting': {
          const spec = collectSettingSpecs(input.roulette).get(action.settingId) ?? actionSpec(action);
          return {
            ...state,
            notice: {
              kind: 'setting',
              settingId: action.settingId,
              value: readSettingValue(state.settings, spec),
            },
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
  value: boolean | number | undefined,
  input: RouletteInput,
): RouletteState {
  const spec = collectSettingSpecs(input.roulette).get(settingId);
  if (!spec) {
    return { ...state, notice: { kind: 'disabled', code: 'SETTING_UNKNOWN' } };
  }
  const current = readSettingValue(state.settings, spec);
  let next: boolean | number;
  if (spec.valueType === 'number') {
    if (value === undefined) {
      // 数值型没有取反语义：保持当前值（UI 用步进/输入框显式给值）。
      next = current;
    } else {
      const numeric = typeof value === 'number' ? value : Number(value);
      next = clamp(Number.isFinite(numeric) ? numeric : (spec.min ?? 0), spec.min, spec.max);
    }
  } else {
    next = value === undefined ? !(current as boolean) : Boolean(value);
  }
  return {
    ...state,
    settings: { ...state.settings, [settingId]: next },
    notice: { kind: 'setting', settingId, value: next },
  };
}
