/**
 * 元数据编辑：显示名 + 普通标签。
 *
 * 为什么需要它：规范 §1 把"维护显示名与普通标签"列为编辑者的核心动作，而此前详情页只能
 * 改备注——页面之外没有任何地方能打标签。
 *
 * 三条界面规则：
 *   - **受控标签只读**（年龄分级）：它的 × 按钮禁用并说明原因，而不是让用户点了收 403；
 *   - 没有实际变化时**不发请求**（每保存一次都会推进 row_version，让别人的 If-Match 失效）；
 *   - 412 不当成"保存失败"：那是并发保护生效，交给调用方刷新后重做。
 */

import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';

import { ApiError, api, modelETag, type ClassifyResult } from '../../api/client';
import { TagChips, describeError } from '../../components/ui';
import {
  canEditMetadata,
  emptyDraft,
  isControlledTag,
  mergeMetadataResult,
  metadataPatch,
  type MetadataDraft,
  type ModelDetail,
  type TagRef,
} from './metadata';

export interface MetadataEditorProps {
  readonly detail: ModelDetail;
  readonly role: string | undefined;
  readonly onSaved: (next: ModelDetail) => void;
  /** 412：数据已被他人修改，调用方负责刷新。 */
  readonly onConflict: () => void;
  readonly onSessionExpired: () => void;
}

const SUGGEST_TYPES = ['custom', 'author', 'work', 'character'] as const;
const SUGGEST_DEBOUNCE_MS = 200;

export function MetadataEditor({
  detail,
  role,
  onSaved,
  onConflict,
  onSessionExpired,
}: MetadataEditorProps): ReactNode {
  const editable = canEditMetadata(role);
  const [draft, setDraft] = useState<MetadataDraft>(() => emptyDraft(detail));
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState<string | null>(null);

  const [prefix, setPrefix] = useState('');
  // 联想返回的是 TagSuggestion（tagId + count），这里映射成最小引用形状。
  const [suggestions, setSuggestions] = useState<readonly TagRef[]>([]);

  const [classifying, setClassifying] = useState(false);
  const [aiResult, setAiResult] = useState<ClassifyResult | null>(null);
  const [aiError, setAiError] = useState<string | null>(null);
  const classifyAbortRef = useRef<AbortController | null>(null);

  // 组件卸载时中止在途的 AI 分类请求，避免导航离开后继续挂着长连接。
  useEffect(() => {
    return () => {
      classifyAbortRef.current?.abort();
      classifyAbortRef.current = null;
    };
  }, []);

  // 详情换了（切版本/刷新）就重置草稿：把上一个版本的编辑内容挂到新版本上是错的。
  const draftFor = useRef(detail.id);
  useEffect(() => {
    if (draftFor.current !== detail.id) {
      draftFor.current = detail.id;
      classifyAbortRef.current?.abort();
      classifyAbortRef.current = null;
      setDraft(emptyDraft(detail));
      setError(null);
      setNotice(null);
      setPrefix('');
      setSuggestions([]);
      setClassifying(false);
      setAiResult(null);
      setAiError(null);
    }
  }, [detail]);

  // 联想：输入停 200ms 再问，避免每个按键一次请求。
  useEffect(() => {
    const term = prefix.trim();
    if (!editable || term === '') {
      setSuggestions([]);
      return;
    }
    let cancelled = false;
    const timer = setTimeout(() => {
      api
        .suggest(term, [...SUGGEST_TYPES], 8)
        .then((items) => {
          if (!cancelled) {
            setSuggestions(items.map((item) => ({ id: item.tagId, name: item.name, type: item.type })));
          }
        })
        .catch(() => {
          // 联想失败不该打断编辑：静默降级成"只能移除/改名"。
          if (!cancelled) setSuggestions([]);
        });
    }, SUGGEST_DEBOUNCE_MS);
    return () => {
      cancelled = true;
      clearTimeout(timer);
    };
  }, [prefix, editable]);

  const removedIds = useMemo(() => new Set(draft.remove), [draft.remove]);
  const visibleTags = detail.tags.filter((tag) => !removedIds.has(tag.id));
  const pendingAdds = draft.add;
  const patch = useMemo(() => metadataPatch(detail, draft), [detail, draft]);

  const addTag = useCallback((tag: TagRef) => {
    setPrefix('');
    setSuggestions([]);
    if (isControlledTag(tag)) {
      // 受控标签不能靠编辑者直接加：这类动作必须走审核。
      setError(new Error(`「${tag.name}」是受控标签（${tag.type}），只能经审核修改。`));
      return;
    }
    setError(null);
    setDraft((current) => {
      const already = current.add.some((item) => item.id === tag.id);
      return already ? current : { ...current, add: [...current.add, tag] };
    });
  }, []);

  const save = (): void => {
    if (saving || patch === null) {
      return;
    }
    const savedFor = detail.id;
    setSaving(true);
    setError(null);
    setNotice(null);
    api
      .patchModel(savedFor, patch, modelETag(savedFor, detail.rowVersion))
      .then((next) => {
        onSaved(mergeMetadataResult(detail, next));
        setDraft(emptyDraft(next));
        setNotice('已保存');
      })
      .catch((cause: unknown) => {
        if (cause instanceof ApiError && cause.status === 401) {
          onSessionExpired();
          return;
        }
        if (cause instanceof ApiError && cause.status === 412) {
          setError(new Error('已被其他人修改（If-Match 不匹配）。已刷新，请重新编辑。'));
          onConflict();
          return;
        }
        setError(cause);
      })
      .finally(() => setSaving(false));
  };

  const runAIClassify = (applyWithCreate: boolean): void => {
    if (classifying || saving) {
      return;
    }
    const targetId = detail.id;
    classifyAbortRef.current?.abort();
    const controller = new AbortController();
    classifyAbortRef.current = controller;

    setClassifying(true);
    setAiError(null);
    setNotice(null);
    api
      .classifyModel(
        targetId,
        applyWithCreate
          ? { apply: true, allowCreateTags: true, minConfidence: 0.01 }
          : { apply: false },
        controller.signal,
      )
      .then(async (res) => {
        if (controller.signal.aborted || draftFor.current !== targetId) {
          return;
        }
        setAiResult(res);
        if (res.applied) {
          const fresh = await api.getModel(targetId, controller.signal);
          if (!controller.signal.aborted && draftFor.current === targetId) {
            onSaved(mergeMetadataResult(detail, fresh));
            setDraft(emptyDraft(fresh));
            setNotice(`已应用 ${res.appliedTags.length} 个 AI 分类标签`);
          }
        }
      })
      .catch((cause: unknown) => {
        if (controller.signal.aborted || draftFor.current !== targetId) {
          return;
        }
        if (cause instanceof ApiError && cause.status === 401) {
          onSessionExpired();
          return;
        }
        if (cause instanceof ApiError && cause.status === 412) {
          setAiError('已被其他人修改，已刷新后请重试。');
          onConflict();
          return;
        }
        if (cause instanceof ApiError && cause.code === 'AI_NOT_CONFIGURED') {
          setAiError('服务端未配置 AI 分类器（需设置 YSMCLOSET_AI_BASE_URL 与 YSMCLOSET_AI_MODEL）。');
          return;
        }
        setAiError(describeError(cause));
      })
      .finally(() => {
        if (classifyAbortRef.current === controller) {
          classifyAbortRef.current = null;
        }
        if (!controller.signal.aborted && draftFor.current === targetId) {
          setClassifying(false);
        }
      });
  };

  const addAllMatched = (): void => {
    if (!aiResult) return;
    for (const tag of aiResult.matchedTags) {
      if (tag.id && !isControlledTag(tag)) {
        addTag({ id: tag.id, type: tag.type, name: tag.name });
      }
    }
  };

  if (!editable) {
    return (
      <section className="panel">
        <h2>标签</h2>
        <TagChips tags={detail.tags} />
        <p className="muted small">当前角色只能查看标签；维护显示名与普通标签需要编辑者权限。</p>
      </section>
    );
  }

  const nameTooLong = draft.displayName.trim().length > 200;

  return (
    <section className="panel">
      <header className="page-header">
        <h2>显示名与标签</h2>
        <div className="columns">
          <button
            type="button"
            className="secondary"
            onClick={() => runAIClassify(false)}
            disabled={classifying || saving}
          >
            {classifying ? 'AI 分类中…' : 'AI 智能分类'}
          </button>
          <button
            type="button"
            className="link"
            onClick={() => {
              setDraft(emptyDraft(detail));
              setError(null);
              setNotice(null);
            }}
            disabled={patch === null && draft.add.length === 0 && draft.remove.length === 0}
          >
            重置
          </button>
        </div>
      </header>

      {aiError ? (
        <p className="banner banner-error" role="alert">
          {aiError}
        </p>
      ) : null}

      {aiResult ? (
        <div className="panel" aria-label="AI 分类建议">
          <div className="page-header">
            <strong>
              AI 分类建议（置信度 {Math.round(aiResult.confidence * 100)}%
              {aiResult.usedVision ? ' · 多模态贴图' : ''}）
            </strong>
            <button type="button" className="link" onClick={() => setAiResult(null)}>
              关闭建议
            </button>
          </div>
          {aiResult.reason ? <p className="muted small">{aiResult.reason}</p> : null}
          {aiResult.matchedTags.length > 0 ? (
            <div>
              <p className="small">匹配到库内标签（点选加入待添加）：</p>
              <ul className="chips">
                {aiResult.matchedTags.map((tag) => (
                  <li key={tag.id ?? `${tag.type}-${tag.name}`} className={`chip chip-${tag.type}`}>
                    <span className="chip-type">{tag.type}</span>
                    <button
                      type="button"
                      className="link"
                      disabled={!tag.id}
                      onClick={() => {
                        if (tag.id) addTag({ id: tag.id, type: tag.type, name: tag.name });
                      }}
                    >
                      + {tag.name}
                    </button>
                  </li>
                ))}
              </ul>
              <button type="button" className="secondary" onClick={addAllMatched}>
                全部加入待添加
              </button>
            </div>
          ) : (
            <p className="muted small">未匹配到新的库内规范标签。</p>
          )}
          {aiResult.suggestedNewTags.length > 0 ? (
            <div>
              <p className="small">建议新建标签（库中尚无）：</p>
              <ul className="chips">
                {aiResult.suggestedNewTags.map((tag) => (
                  <li key={`new-${tag.type}-${tag.name}`} className={`chip chip-${tag.type}`}>
                    <span className="chip-type">{tag.type}</span>
                    <span className="chip-name">{tag.name}</span>
                  </li>
                ))}
              </ul>
              {role === 'admin' ? (
                <button
                  type="button"
                  onClick={() => runAIClassify(true)}
                  disabled={classifying || saving}
                >
                  创建新标签并直接应用
                </button>
              ) : (
                <p className="muted small">新建规范标签需管理员权限。</p>
              )}
            </div>
          ) : null}
        </div>
      ) : null}

      <label>
        显示名
        <input
          value={draft.displayName}
          onChange={(event) => setDraft((current) => ({ ...current, displayName: event.target.value }))}
          maxLength={200}
        />
      </label>
      <p className="muted small">
        {nameTooLong ? '超过 200 字符，服务端会拒绝。' : `${draft.displayName.trim().length}/200`}
        {' · '}显示名同时决定检索词与（未分组模型的）组标题。
      </p>

      <h3>当前标签</h3>
      {visibleTags.length === 0 && pendingAdds.length === 0 ? (
        <p className="muted">无标签</p>
      ) : (
        <ul className="chips">
          {visibleTags.map((tag) => {
            const controlled = isControlledTag(tag);
            return (
              <li key={tag.id} className={`chip chip-${tag.type}`}>
                <span className="chip-type">{tag.type}</span>
                <span className="chip-name">{tag.name}</span>
                <button
                  type="button"
                  className="chip-remove"
                  aria-label={`移除标签 ${tag.name}`}
                  title={controlled ? '受控标签只能经审核修改' : undefined}
                  disabled={controlled}
                  onClick={() => setDraft((current) => ({ ...current, remove: [...current.remove, tag.id] }))}
                >
                  ×
                </button>
              </li>
            );
          })}
          {pendingAdds.map((tag) => (
            <li key={`add-${tag.id}`} className={`chip chip-${tag.type} chip-pending`}>
              <span className="chip-type">{tag.type}</span>
              <span className="chip-name">{tag.name}</span>
              <span className="muted small">待添加</span>
              <button
                type="button"
                className="chip-remove"
                aria-label={`取消添加标签 ${tag.name}`}
                onClick={() =>
                  setDraft((current) => ({ ...current, add: current.add.filter((item) => item.id !== tag.id) }))
                }
              >
                ×
              </button>
            </li>
          ))}
        </ul>
      )}

      <label>
        添加标签（输入前缀联想已有标签）
        <input
          value={prefix}
          onChange={(event) => setPrefix(event.target.value)}
          placeholder="如 miku"
          maxLength={100}
        />
      </label>
      {suggestions.length > 0 ? (
        <ul className="chips" aria-label="标签联想">
          {suggestions.map((tag) => (
            <li key={tag.id} className={`chip chip-${tag.type}`}>
              <span className="chip-type">{tag.type}</span>
              <button type="button" className="link" onClick={() => addTag(tag)}>
                {tag.name}
              </button>
            </li>
          ))}
        </ul>
      ) : null}
      <p className="muted small">
        联想只返回标签名，不返回模型；新建标签请到「标签策略」页。受控标签（年龄分级）不能在这里改。
      </p>

      <div className="columns">
        <button type="button" onClick={save} disabled={saving || patch === null || nameTooLong}>
          {saving ? '保存中…' : '保存'}
        </button>
        {patch === null ? <span className="muted small">没有改动</span> : <span className="muted small">将写入：{describePatch(patch)}</span>}
      </div>

      {error ? (
        <p className="banner banner-error" role="alert">
          {describeError(error)}
        </p>
      ) : null}
      {notice ? (
        <p className="banner banner-ok" role="status">
          {notice}
        </p>
      ) : null}
    </section>
  );
}

/** 把 PATCH 的字段翻译成一句人话（让用户在点保存前知道会发生什么）。 */
function describePatch(patch: {
  readonly displayName?: string;
  readonly addTags?: readonly string[];
  readonly removeTags?: readonly string[];
}): string {
  const parts: string[] = [];
  if (patch.displayName !== undefined) parts.push(`显示名 → ${patch.displayName}`);
  if (patch.addTags !== undefined) parts.push(`添加 ${patch.addTags.length} 个标签`);
  if (patch.removeTags !== undefined) parts.push(`移除 ${patch.removeTags.length} 个标签`);
  return parts.join('，');
}
