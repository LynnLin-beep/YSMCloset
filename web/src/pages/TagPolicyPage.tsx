import { useCallback, useEffect, useState, type FormEvent, type ReactNode } from 'react';

import { ApiError, api, type Group, type PolicyImpact, type Tag, type TagPolicy } from '../api/client';
import { Empty, ErrorBanner, Loading } from '../components/ui';
import type { TagType } from '../features/search/facets';
import { TAG_TYPES } from '../features/search/facets';

const TAG_TYPE_LABELS: Record<TagType, string> = {
  author: '作者',
  work: '作品',
  character: '角色',
  rating: '年龄分级',
  custom: '自定义',
};

export interface TagPolicyPageProps {
  readonly onSessionExpired: () => void;
}

export function TagPolicyPage({ onSessionExpired }: TagPolicyPageProps): ReactNode {
  const [tags, setTags] = useState<readonly Tag[]>([]);
  const [policies, setPolicies] = useState<readonly TagPolicy[]>([]);
  const [groups, setGroups] = useState<readonly Group[]>([]);
  const [selectedTag, setSelectedTag] = useState('');
  const [impact, setImpact] = useState<PolicyImpact | null>(null);
  const [allowed, setAllowed] = useState<readonly string[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<unknown>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [reload, setReload] = useState(0);
  const [newType, setNewType] = useState<TagType>('custom');
  const [newName, setNewName] = useState('');

  const handleError = useCallback(
    (cause: unknown) => {
      if (cause instanceof ApiError && cause.status === 401) {
        onSessionExpired();
        return;
      }
      setError(cause);
    },
    [onSessionExpired],
  );

  useEffect(() => {
    let cancelled = false;
    setLoading(true);
    setError(null);
    Promise.all([api.listTags(undefined, null, 200), api.listTagPolicies(), api.listGroups()])
      .then(([nextTags, nextPolicies, nextGroups]) => {
        if (!cancelled) {
          setTags(nextTags);
          setPolicies(nextPolicies);
          setGroups(nextGroups);
        }
      })
      .catch((cause: unknown) => {
        if (!cancelled) handleError(cause);
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [reload, handleError]);

  const chooseTag = async (tagId: string): Promise<void> => {
    setSelectedTag(tagId);
    setImpact(null);
    setNotice(null);
    if (!tagId) {
      setAllowed([]);
      return;
    }
    const existing = policies.find((policy) => policy.tagId === tagId);
    setAllowed(existing?.groupIds ?? []);
    try {
      const nextImpact = await api.getPolicyImpact(tagId);
      setImpact(nextImpact);
    } catch (cause) {
      handleError(cause);
    }
  };

  const savePolicy = async (): Promise<void> => {
    if (!selectedTag) {
      return;
    }
    setNotice(null);
    setError(null);
    try {
      await api.setTagPolicy(selectedTag, allowed);
      setNotice(
        allowed.length === 0
          ? '已保存：空允许集合，任何人都不可读该标签下的模型。'
          : `已保存：${allowed.length} 个组可读。`,
      );
      setReload((value) => value + 1);
    } catch (cause) {
      handleError(cause);
    }
  };

  const createTag = async (event: FormEvent<HTMLFormElement>): Promise<void> => {
    event.preventDefault();
    setError(null);
    setNotice(null);
    try {
      const tag = await api.createTag(newType, newName);
      setNewName('');
      setNotice(`已创建标签 ${tag.name}（${tag.type}）。`);
      setReload((value) => value + 1);
    } catch (cause) {
      handleError(cause);
    }
  };

  const tagById = new Map(tags.map((tag) => [tag.id, tag]));
  const groupById = new Map(groups.map((group) => [group.id, group]));

  return (
    <div className="page policy-page">
      <header className="page-header">
        <h1>标签策略</h1>
        <button type="button" onClick={() => setReload((value) => value + 1)}>
          刷新
        </button>
      </header>
      <p className="muted small">
        受限标签对同一标签满足任意允许组即可；跨标签必须全部满足。空允许集合表示任何人都不可读。
        修改前先显示影响面（只统计调用方可见部分）。
      </p>

      {notice ? <p className="banner banner-ok">{notice}</p> : null}
      {error ? <ErrorBanner error={error} onRetry={() => setReload((value) => value + 1)} /> : null}
      {loading ? <Loading /> : null}

      <section className="panel">
        <h2>现有策略</h2>
        {!loading && policies.length === 0 ? <Empty label="当前没有受限标签策略。" /> : null}
        <ul className="rows">
          {policies.map((policy) => {
            const tag = tagById.get(policy.tagId);
            return (
              <li key={policy.tagId} className="row">
                <div className="grow">
                  <strong>{tag ? `${tag.name}（${TAG_TYPE_LABELS[tag.type]}）` : policy.tagId}</strong>
                  <p className="muted small">
                    允许组：{policy.groupIds.length === 0 ? '空集合（任何人都不可读）' : policy.groupIds.map((id) => groupById.get(id)?.name ?? id).join('、')}
                  </p>
                </div>
                <button type="button" onClick={() => void chooseTag(policy.tagId)}>
                  编辑
                </button>
              </li>
            );
          })}
        </ul>
      </section>

      <section className="panel">
        <h2>设置受限标签</h2>
        <label>
          标签
          <select value={selectedTag} onChange={(event) => void chooseTag(event.target.value)}>
            <option value="">请选择</option>
            {tags.map((tag) => (
              <option key={tag.id} value={tag.id}>
                {tag.name}（{TAG_TYPE_LABELS[tag.type]}）
              </option>
            ))}
          </select>
        </label>

        {selectedTag ? (
          <>
            <div className="banner banner-info small">
              影响面：受影响模型 {impact?.affectedCount ?? '—'} 个；其中当前账户可见 {impact?.visibleToCaller ?? '—'} 个。
            </div>
            <fieldset className="groups-fieldset">
              <legend>允许读取的组</legend>
              {groups.length === 0 ? <p className="muted">还没有组。</p> : null}
              {groups.map((group) => (
                <label key={group.id} className="inline">
                  <input
                    type="checkbox"
                    checked={allowed.includes(group.id)}
                    onChange={(event) => {
                      setAllowed((current) =>
                        event.target.checked
                          ? [...current, group.id]
                          : current.filter((id) => id !== group.id),
                      );
                    }}
                  />
                  {group.name}
                </label>
              ))}
            </fieldset>
            {allowed.length === 0 ? (
              <p className="banner banner-warn small">
                警告：当前允许集合为空，保存后该标签下的模型对任何人都不可读。
              </p>
            ) : null}
            <button type="button" onClick={() => void savePolicy()}>
              保存策略
            </button>
          </>
        ) : null}
      </section>

      <section className="panel">
        <h2>新建标签</h2>
        <form className="inline-form" onSubmit={(event) => void createTag(event)}>
          <select value={newType} onChange={(event) => setNewType(event.target.value as TagType)}>
            {TAG_TYPES.map((type) => (
              <option key={type} value={type}>
                {TAG_TYPE_LABELS[type]}
              </option>
            ))}
          </select>
          <input
            placeholder="标签名称"
            value={newName}
            maxLength={200}
            onChange={(event) => setNewName(event.target.value)}
            required
          />
          <button type="submit">创建</button>
        </form>
      </section>
    </div>
  );
}
