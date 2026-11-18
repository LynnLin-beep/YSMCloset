/**
 * 轮盘菜单面板：渲染有限槽位、禁用原因与键盘可访问列表。
 * 状态机是纯函数（roulette.ts），这里只负责把状态映射到可访问的 DOM。
 */

import { useEffect, useId, useMemo, useRef, useState, type KeyboardEvent, type ReactNode } from 'react';

import type { Roulette, WheelAction } from './ir';
import {
  SLOTS_PER_PAGE,
  currentMenu,
  initialRouletteState,
  menuPageCount,
  reduce,
  rouletteSlots,
  type RouletteEvent,
  type RouletteInput,
  type RouletteNotice,
  type RouletteState,
} from './roulette';

export interface RoulettePanelProps {
  readonly roulette: Roulette | null;
  readonly clipIds: readonly string[];
  readonly onPlay: (clipId: string) => void;
}

function noticeText(notice: RouletteNotice): string {
  switch (notice.kind) {
    case 'play':
      return `正在播放：${notice.clipId}`;
    case 'submenu':
      return '已进入子菜单';
    case 'back':
      return '已返回上一级';
    case 'setting':
      return `配置 ${notice.settingId} = ${String(notice.value)}（仅影响预览）`;
    case 'unsupported':
      return `此动作暂不支持：${notice.code}`;
    case 'disabled':
      return `不可用：${notice.code}`;
    default:
      return '';
  }
}

function settingDefault(action: Extract<WheelAction, { kind: 'setting' }>): boolean | number {
  return action.valueType === 'number' ? (action.min ?? 0) : false;
}

export function RoulettePanel({ roulette, clipIds, onPlay }: RoulettePanelProps): ReactNode {
  const clipKey = clipIds.join('\u0000');
  const input = useMemo<RouletteInput>(
    () => ({ roulette, clipIds: clipKey.length === 0 ? [] : clipKey.split('\u0000') }),
    [roulette, clipKey],
  );
  const [state, setState] = useState<RouletteState>(initialRouletteState);
  const instanceId = useId();
  const itemRefs = useRef<Array<HTMLButtonElement | null>>([]);

  useEffect(() => {
    setState(initialRouletteState());
  }, [roulette]);

  const dispatch = (event: RouletteEvent): RouletteState => {
    const next = reduce(state, event, input);
    setState(next);
    if (next.notice?.kind === 'play') {
      onPlay(next.notice.clipId);
    }
    return next;
  };

  const focusSlot = (index: number): void => {
    const node = itemRefs.current[index];
    node?.focus();
  };

  const onKeyDown = (event: KeyboardEvent<HTMLUListElement>): void => {
    if (!state.open) {
      return;
    }
    switch (event.key) {
      case 'ArrowDown':
        event.preventDefault();
        dispatch({ type: 'move', delta: 1 });
        focusSlot((state.focus + 1) % SLOTS_PER_PAGE);
        break;
      case 'ArrowUp':
        event.preventDefault();
        dispatch({ type: 'move', delta: -1 });
        focusSlot((state.focus - 1 + SLOTS_PER_PAGE) % SLOTS_PER_PAGE);
        break;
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
      case 'Enter':
      case ' ':
        event.preventDefault();
        dispatch({ type: 'activate', index: state.focus });
        break;
      case 'Escape':
        event.preventDefault();
        dispatch({ type: 'close' });
        break;
      case 'Backspace':
        event.preventDefault();
        dispatch({ type: 'back' });
        break;
      default:
        break;
    }
  };

  const menu = currentMenu(state, input);
  const slots = rouletteSlots(state, input);
  const pages = menuPageCount(state, input);
  const settingActions = (menu?.items ?? [])
    .map((item) => item.action)
    .filter((action): action is Extract<WheelAction, { kind: 'setting' }> => action.kind === 'setting');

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
          <span className="muted">{roulette ? '键盘：↑↓ 移动，Enter 激活，Esc 关闭' : '该模型没有轮盘数据'}</span>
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
          <ul
            className="roulette-list"
            role="list"
            aria-label="轮盘动作列表"
            onKeyDown={onKeyDown}
          >
            {slots.map((slot) => {
              const isFocused = slot.index % SLOTS_PER_PAGE === state.focus;
              return (
                <li key={slot.index}>
                  <button
                    type="button"
                    ref={(node) => {
                      itemRefs.current[slot.index % SLOTS_PER_PAGE] = node;
                    }}
                    className={`roulette-item${slot.enabled ? '' : ' is-disabled'}${isFocused ? ' is-focused' : ''}`}
                    aria-disabled={!slot.enabled}
                    aria-describedby={slot.disabledReason ? `${instanceId}-slot-reason-${slot.index}` : undefined}
                    data-slot={slot.index}
                    onClick={() => dispatch({ type: 'activate', index: slot.index })}
                  >
                    <span className="slot-index">{slot.index + 1}</span>
                    <span className="slot-label">
                      {slot.label || '（空槽）'}
                    </span>
                    <span className="slot-kind">{slot.actionKind}</span>
                    {slot.actionKind === 'setting' ? (
                      <span className="slot-value">= {String(slot.settingValue)}</span>
                    ) : null}
                  </button>
                  {slot.disabledReason ? (
                    <span id={`${instanceId}-slot-reason-${slot.index}`} className="slot-reason">
                      禁用原因：{slot.disabledReason}
                    </span>
                  ) : null}
                </li>
              );
            })}
          </ul>

          {settingActions.length > 0 ? (
            <div className="roulette-settings">
              {settingActions.map((action) => {
                const value = state.settings[action.settingId] ?? settingDefault(action);
                return (
                  <label key={action.settingId} className="setting">
                    {action.settingId}
                    {action.valueType === 'number' ? (
                      <input
                        type="number"
                        value={typeof value === 'number' ? value : 0}
                        min={action.min}
                        max={action.max}
                        onChange={(event) =>
                          dispatch({
                            type: 'setting',
                            settingId: action.settingId,
                            value: Number(event.target.value),
                          })
                        }
                      />
                    ) : (
                      <input
                        type="checkbox"
                        checked={Boolean(value)}
                        onChange={(event) =>
                          dispatch({
                            type: 'setting',
                            settingId: action.settingId,
                            value: event.target.checked,
                          })
                        }
                      />
                    )}
                  </label>
                );
              })}
            </div>
          ) : null}
        </>
      ) : null}

      {state.notice ? (
        <p className={`roulette-notice notice-${state.notice.kind}`} role="status">
          {noticeText(state.notice)}
        </p>
      ) : null}
    </div>
  );
}
