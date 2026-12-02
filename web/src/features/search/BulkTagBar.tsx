/**
 * 批量打标工具条：把"选中若干模型 → 加/删一个标签"做成一次动作。
 *
 * 为什么需要它：规范 §1 把"批量打标"列为编辑者能力，而此前 `POST /models/bulk-tag`
 * 没有任何调用方——只能一条条 PATCH。
 *
 * 三条与后端语义对齐的规则：
 *   - 每项带**选中时**的 `expectedRowVersion`（乐观并发）；任一项过期 ⇒ 整批 412，
 *     所以这里把它当"并发保护生效"处理（提示 + 让调用方刷新），不是"保存失败"；
 *   - 一次最多 100 项（服务端超限是整批 422），超出自动切批，逐批报告；
 *   - 年龄分级等受控标签不能在这里加（只能经审核），联想里也不提供。
 */

import { useCallback, useEffect, useMemo, useState, type ReactNode } from 'react';

import { ApiError, api, type TagType } from '../../api/client';
import { describeError } from '../../components/ui';
import { chunkSelection, type BulkTagItem } from './selection';

export interface BulkTagBarProps {
  readonly selected: ReadonlyMap<string, number>;
  /** 应用成功：调用方负责刷新列表并清空选择（rowVersion 已变）。 */
  readonly onApplied: (updated: number) => void;
  readonly onClear: () => void;
  readonly onSessionExpired: () => void;
  /** 412：其中至少一项已被他人修改，调用方刷新后用户重做。 */
  readonly onConflict: () => void;
}

interface TagRef {
  readonly id: string;
  readonly name: string;
  readonly type: TagType;
}

// 与详情页一致：受控标签（rating）不在这里提供。
const BULK_TAG_TYPES: readonly TagType[] = ['custom', 'author', 'work', 'character'];
const SUGGEST_DEBOUNCE_MS = 200;

export function BulkTagBar({
  selected,
  onApplied,
  onClear,
  onSessionExpired,
  onConflict,
}: BulkTagBarProps): ReactNode {
  const [prefix, setPrefix] = useState('');
  const [suggestions, setSuggestions] = useState<readonly TagRef[]>([]);
  const [picked, setPicked] = useState<TagRef | null>(null);
  const [mode, setMode] = useState<'add' | 'remove'>('add');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<unknown>(null);

  const count = selected.size;
  const batches = useMemo(() => chunkSelection(selected, 100), [selected]);

  useEffect(() => {
    const term = prefix.trim();
    if (term === '') {
      setSuggestions([]);
      return;
    }
    let cancelled = false;
    const timer = setTimeout(() => {
      api
        .suggest(term, [...BULK_TAG_TYPES], 8)
        .then((items) => {
          if (!cancelled) {
            setSuggestions(items.map((item) => ({ id: item.tagId, name: item.name, type: item.type })));
          }
        })
        .catch(() => {
          if (!cancelled) setSuggestions([]);
        });
    }, SUGGEST_DEBOUNCE_MS);
    return () => {
      cancelled = true;
      clearTimeout(timer);
    };
  }, [prefix]);

  const apply = useCallback(async () => {
    if (picked === null || busy || batches.length === 0) {
      return;
    }
    setBusy(true);
    setError(null);
    let updated = 0;
    try {
      for (const batch of batches) {
        const res = await api.bulkTag({
          items: batch satisfies BulkTagItem[],
          ...(mode === 'add' ? { addTags: [picked.id] } : { removeTags: [picked.id] }),
        });
        updated += res.updated.length;
      }
      onApplied(updated);
    } catch (cause) {
      if (cause instanceof ApiError && cause.status === 401) {
        onSessionExpired();
        return;
      }
      if (cause instanceof ApiError && cause.status === 412) {
        setError(new Error('其中至少一项已被他人修改（If-Match 不匹配）。列表已刷新，请重新选择后再试。'));
        onConflict();
        return;
      }
      setError(cause);
    } finally {
      setBusy(false);
    }
  }, [picked, busy, batches, mode, onApplied, onSessionExpired, onConflict]);

  if (count === 0) {
    return null;
  }

  return (
    <section className="panel bulk-bar" aria-label="批量打标">
      <header className="page-header">
        <h2>批量打标</h2>
        <span className="muted small">
          已选 {count} 项{batches.length > 1 ? `（分 ${batches.length} 批提交）` : ''}
        </span>
      </header>

      <div className="columns">
        <label>
          查找标签
          <input
            value={prefix}
            onChange={(event) => setPrefix(event.target.value)}
            placeholder="输入前缀联想，如 miku"
            maxLength={100}
          />
        </label>
        <label>
          动作
          <select value={mode} onChange={(event) => setMode(event.target.value as 'add' | 'remove')}>
            <option value="add">添加标签</option>
            <option value="remove">移除标签</option>
          </select>
        </label>
        <span className="muted small">
          当前标签：{picked === null ? '（未选择）' : `${picked.type}:${picked.name}`}
        </span>
      </div>

      {suggestions.length > 0 ? (
        <ul className="chips" aria-label="标签联想">
          {suggestions.map((tag) => (
            <li key={tag.id} className={`chip chip-${tag.type}`}>
              <span className="chip-type">{tag.type}</span>
              <button
                type="button"
                className="link"
                aria-pressed={picked?.id === tag.id}
                onClick={() => {
                  setPicked(tag);
                  setPrefix('');
                  setSuggestions([]);
                }}
              >
                {tag.name}
              </button>
            </li>
          ))}
        </ul>
      ) : null}

      <div className="columns">
        <button type="button" onClick={() => void apply()} disabled={picked === null || busy}>
          {busy ? '提交中…' : mode === 'add' ? `添加「${picked?.name ?? '…'}」` : `移除「${picked?.name ?? '…'}」`}
        </button>
        <button type="button" onClick={onClear} disabled={busy}>
          清空选择
        </button>
        <span className="muted small">
          受控标签（年龄分级）不在这里提供：它只能经审核修改。批量打标会逐项写审计，并触发文件名同步（若该根开启）。
        </span>
      </div>

      {error ? (
        <p className="banner banner-error" role="alert">
          {describeError(error)}
        </p>
      ) : null}
    </section>
  );
}
