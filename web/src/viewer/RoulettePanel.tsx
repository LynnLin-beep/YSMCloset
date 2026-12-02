/**
 * 轮盘菜单面板：渲染有限槽位、禁用原因与键盘可访问列表。
 * 状态机是纯函数（roulette.ts），这里只负责把状态映射到可访问的 DOM。
 *
 * 动作映射：
 * - play ▶：按钮，播放动画。
 * - submenu ▸：按钮，进入子菜单。深度口径与后端 internal/formats.MaxRouletteDepth 一致：
 *   根菜单深度 0，最多再嵌 MAX_SUBMENU_DEPTH（=3）层，即菜单栈（path）最长 4 项；
 *   超限的槽位在状态机里标记 MENU_DEPTH 并禁用，不会真的进入。
 * - back ↩：按钮，回退一层；根菜单上标记 aria-disabled 并给出原因。
 * - setting：开关（bool）或数字输入（number，带 min/max），值由状态机夹紧。
 * - unsupported ⊘：aria-disabled，保留可聚焦以便读出 reasonCode，点击不触发动作。
 */

import { useEffect, useId, useMemo, useRef, useState, type KeyboardEvent, type ReactNode } from 'react';

import type { Roulette } from './ir';
import {
  MAX_SUBMENU_DEPTH,
  SLOTS_PER_PAGE,
  currentMenu,
  initialRouletteState,
  menuPageCount,
  menuTrail,
  reduce,
  rouletteSlots,
  type RouletteEvent,
  type RouletteInput,
  type RouletteNotice,
  type RouletteSlot,
  type RouletteState,
  type SlotActionKind,
} from './roulette';

export interface RoulettePanelProps {
  readonly roulette: Roulette | null;
  readonly clipIds: readonly string[];
  /** 当前模型标识：变化时清空轮盘配置，避免不同模型串味。 */
  readonly modelKey?: string | null;
  readonly onPlay: (clipId: string) => void;
}

const ACTION_GLYPH: Record<SlotActionKind, string> = {
  play: '▶',
  submenu: '▸',
  back: '↩',
  setting: '⚙',
  unsupported: '⊘',
  empty: '·',
};

const ACTION_LABEL: Record<SlotActionKind, string> = {
  play: '播放动画',
  submenu: '子菜单',
  back: '返回上一级',
  setting: '预览配置',
  unsupported: '暂不支持',
  empty: '空槽',
};

const REASON_TEXT: Record<string, string> = {
  EMPTY_SLOT: '空槽',
  CLIP_MISSING: '动画不存在',
  MENU_MISSING: '子菜单缺失',
  MENU_DEPTH: `子菜单深度已达上限（${MAX_SUBMENU_DEPTH} 层，对应后端 MaxRouletteDepth）`,
  BACK_AT_ROOT: '已在根菜单',
  UNKNOWN_ACTION: '未知动作',
  MENU_UNAVAILABLE: '该模型没有轮盘数据',
  MENU_CLOSED: '轮盘未打开',
  SETTING_UNKNOWN: '未知配置项',
};

function reasonText(code: string): string {
  return REASON_TEXT[code] ?? code;
}

function noticeText(notice: RouletteNotice): string {
  switch (notice.kind) {
    case 'play':
      return `正在播放：${notice.clipId}`;
    case 'submenu':
      return '已进入子菜单';
    case 'back':
      return notice.atRoot ? '已在根菜单，无法继续返回' : '已返回上一级';
    case 'setting':
      return `配置 ${notice.settingId} = ${String(notice.value)}（仅影响预览）`;
    case 'unsupported':
      return `此动作暂不支持：${reasonText(notice.code)}（${notice.code}）`;
    case 'disabled':
      return `不可用：${reasonText(notice.code)}（${notice.code}）`;
    default:
      return '';
  }
}

function isEditableTarget(target: EventTarget | null): boolean {
  return (
    target instanceof HTMLElement &&
    (target instanceof HTMLInputElement ||
      target instanceof HTMLTextAreaElement ||
      target instanceof HTMLSelectElement ||
      target.isContentEditable)
  );
}

export function RoulettePanel({ roulette, clipIds, modelKey = null, onPlay }: RoulettePanelProps): ReactNode {
  const clipKey = clipIds.join('\u0000');
  const input = useMemo<RouletteInput>(
    () => ({
      roulette,
      clipIds: clipKey.length === 0 ? [] : clipKey.split('\u0000'),
      modelKey,
    }),
    [roulette, clipKey, modelKey],
  );
  const [state, setState] = useState<RouletteState>(initialRouletteState);
  const instanceId = useId();
  const itemRefs = useRef<Array<HTMLElement | null>>([]);

  // 换模型（或轮盘数据本身换了）时清空：配置不跨模型。
  useEffect(() => {
    setState(initialRouletteState());
  }, [roulette, modelKey]);

  const dispatch = (event: RouletteEvent): RouletteState => {
    const next = reduce(state, event, input);
    setState(next);
    if (next.notice?.kind === 'play') {
      onPlay(next.notice.clipId);
    }
    return next;
  };

  const focusSlot = (index: number): void => {
    itemRefs.current[index]?.focus();
  };

  const onKeyDown = (event: KeyboardEvent<HTMLUListElement>): void => {
    if (!state.open) {
      return;
    }
    // Esc 在任何控件上都关闭轮盘。
    if (event.key === 'Escape') {
      event.preventDefault();
      dispatch({ type: 'close' });
      return;
    }
    // 输入控件自己处理方向键/空格/回车/退格，避免抢走数字输入与开关的键盘语义。
    if (isEditableTarget(event.target)) {
      return;
    }
    switch (event.key) {
      case 'ArrowDown': {
        event.preventDefault();
        const next = (state.focus + 1) % SLOTS_PER_PAGE;
        dispatch({ type: 'move', delta: 1 });
        focusSlot(next);
        break;
      }
      case 'ArrowUp': {
        event.preventDefault();
        const next = (state.focus - 1 + SLOTS_PER_PAGE) % SLOTS_PER_PAGE;
        dispatch({ type: 'move', delta: -1 });
        focusSlot(next);
        break;
      }
      case 'Home':
        event.preventDefault();
        dispatch({ type: 'focus', index: 0 });
        focusSlot(0);
        break;
      case 'End':
        event.preventDefault();
        dispatch({ type: 'focus', index: SLOTS_PER_PAGE - 1 });
        focusSlot(SLOTS_PER_PAGE - 1);
        break;
      case 'Backspace':
        event.preventDefault();
        dispatch({ type: 'back' });
        break;
      default:
        // Enter/空格交给原生 button / input 的点击与切换语义。
        break;
    }
  };

  const menu = currentMenu(state, input);
  const slots = rouletteSlots(state, input);
  const pages = menuPageCount(state, input);
  const crumbs = menuTrail(state, input);

  const registerSlot = (index: number) => (node: HTMLElement | null): void => {
    itemRefs.current[index] = node;
  };

  const settingControl = (slot: RouletteSlot): ReactNode => {
    const spec = slot.settingSpec;
    if (!spec) {
      return <span className="slot-value">缺少配置声明</span>;
    }
    if (spec.valueType === 'number') {
      const value = typeof slot.settingValue === 'number' ? slot.settingValue : (spec.min ?? 0);
      return (
        <input
          type="number"
          ref={registerSlot(slot.index % SLOTS_PER_PAGE)}
          className="setting-number"
          value={value}
          min={spec.min}
          max={spec.max}
          step={1}
          aria-label={`${slot.label}（数值配置，范围 ${spec.min ?? '不限'}..${spec.max ?? '不限'}）`}
          onFocus={() => {
            if (state.focus !== slot.index % SLOTS_PER_PAGE) {
              dispatch({ type: 'focus', index: slot.index % SLOTS_PER_PAGE });
            }
          }}
          onChange={(event) => {
            const raw = event.target.value;
            if (raw === '') {
              return;
            }
            const parsed = Number(raw);
            if (!Number.isFinite(parsed)) {
              return;
            }
            dispatch({ type: 'setting', settingId: spec.settingId, value: parsed });
          }}
        />
      );
    }
    return (
      <input
        type="checkbox"
        role="switch"
        ref={registerSlot(slot.index % SLOTS_PER_PAGE)}
        className="setting-toggle"
        checked={slot.settingValue === true}
        aria-checked={slot.settingValue === true}
        aria-label={`${slot.label}（开关配置）`}
        onFocus={() => {
          if (state.focus !== slot.index % SLOTS_PER_PAGE) {
            dispatch({ type: 'focus', index: slot.index % SLOTS_PER_PAGE });
          }
        }}
        onChange={(event) => {
          dispatch({ type: 'setting', settingId: spec.settingId, value: event.target.checked });
        }}
      />
    );
  };

  return (
    <div className="roulette">
      <div className="control-row">
        <button
          type="button"
          onClick={() => dispatch({ type: 'open' })}
          disabled={!roulette}
          aria-expanded={state.open}
        >
          打开轮盘
        </button>
        <button type="button" onClick={() => dispatch({ type: 'close' })} disabled={!state.open}>
          关闭
        </button>
        {state.open ? (
          <span className="muted">
            {menu?.label ?? menu?.id ?? '菜单'} · 第 {state.page + 1}/{pages} 页
          </span>
        ) : (
          <span className="muted">
            {roulette ? '键盘：Tab 聚焦，↑↓ 移动，Enter/空格 激活，Backspace 返回，Esc 关闭' : '该模型没有轮盘数据'}
          </span>
        )}
        {state.open && pages > 1 ? (
          <>
            <button type="button" onClick={() => dispatch({ type: 'page', delta: -1 })}>
              上一页
            </button>
            <button type="button" onClick={() => dispatch({ type: 'page', delta: 1 })}>
              下一页
            </button>
          </>
        ) : null}
      </div>

      {state.open ? (
        <>
          <nav className="roulette-breadcrumb" aria-label="轮盘路径">
            <ol>
              {crumbs.map((crumb, index) => (
                <li key={crumb.id}>
                  {index === crumbs.length - 1 ? (
                    <span aria-current="page">{crumb.label}</span>
                  ) : (
                    <span>{crumb.label}</span>
                  )}
                  {index < crumbs.length - 1 ? <span className="crumb-separator">›</span> : null}
                </li>
              ))}
            </ol>
          </nav>

          <ul className="roulette-list" role="list" aria-label="轮盘动作列表" onKeyDown={onKeyDown}>
            {slots.map((slot) => {
              const localIndex = slot.index % SLOTS_PER_PAGE;
              const isFocused = localIndex === state.focus;
              const reasonId = slot.reasonCode ? `${instanceId}-slot-reason-${slot.index}` : undefined;
              const classes = `roulette-item${slot.enabled ? '' : ' is-disabled'}${isFocused ? ' is-focused' : ''}`;

              if (slot.actionKind === 'setting') {
                return (
                  <li key={slot.index}>
                    <div className={classes} data-slot={slot.index} data-setting-id={slot.settingSpec?.settingId}>
                      <span className="slot-index" aria-hidden="true">
                        {slot.index + 1}
                      </span>
                      <span className="slot-glyph" aria-hidden="true">
                        {ACTION_GLYPH.setting}
                      </span>
                      <span className="slot-label">{slot.label}</span>
                      <span className="slot-kind">{ACTION_LABEL.setting}</span>
                      {settingControl(slot)}
                    </div>
                  </li>
                );
              }

              // onClick 必须传**页内**下标：activate 会先把 index 夹到
              // [0, SLOTS_PER_PAGE-1] 再取当页槽位。传全局下标（第 2 页是 8..15）会被夹成 7，
              // 于是翻到第 2 页后点任何槽都激活第 8 个槽（键盘路径本来就用 focus=页内，无此问题）。
              return (
                <li key={slot.index}>
                  <button
                    type="button"
                    ref={registerSlot(localIndex)}
                    className={classes}
                    aria-disabled={!slot.enabled}
                    aria-describedby={reasonId}
                    data-slot={slot.index}
                    data-action={slot.actionKind}
                    data-reason={slot.reasonCode ?? undefined}
                    onFocus={() => {
                      if (state.focus !== localIndex) {
                        dispatch({ type: 'focus', index: localIndex });
                      }
                    }}
                    onClick={() => dispatch({ type: 'activate', index: localIndex })}
                  >
                    <span className="slot-index" aria-hidden="true">
                      {slot.index + 1}
                    </span>
                    <span className="slot-glyph" aria-hidden="true">
                      {ACTION_GLYPH[slot.actionKind]}
                    </span>
                    <span className="slot-label">{slot.label || '（空槽）'}</span>
                    <span className="slot-kind">{ACTION_LABEL[slot.actionKind]}</span>
                    {slot.actionKind === 'unsupported' && slot.reasonCode ? (
                      <span className="slot-value slot-code">{slot.reasonCode}</span>
                    ) : null}
                  </button>
                  {slot.reasonCode ? (
                    <span id={reasonId} className="slot-reason">
                      禁用原因：{reasonText(slot.reasonCode)}（{slot.reasonCode}）
                    </span>
                  ) : null}
                </li>
              );
            })}
          </ul>
        </>
      ) : null}

      {state.notice ? (
        <p className={`roulette-notice notice-${state.notice.kind}`} role="status" aria-live="polite">
          {noticeText(state.notice)}
        </p>
      ) : null}
    </div>
  );
}
