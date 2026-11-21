import { describe, expect, it } from 'vitest';

import { ApiError } from '../../api/client';
import {
  SERVER_NOTES_CHANGED_NOTICE,
  canEditNotes,
  downloadErrorMessage,
  downloadState,
  isCurrentScope,
  mergeSavedDetail,
  notesFieldError,
  orderVersions,
  pickDefaultVersion,
  resolveNotesDraft,
  serverNotesChanged,
  shouldWriteBackSavedDetail,
  versionCountLabel,
  type DetailScope,
  type ModelDetail,
  type ModelVersion,
  type VersionLike,
} from './versions';

const version = (input: Partial<ModelVersion> & { readonly modelId: string }): ModelVersion => ({
  versionLabel: '',
  versionSort: 0,
  state: 'published',
  capability: { indexed: 'ok', static: 'ok', wheel: 'ok' },
  isCurrent: false,
  ...input,
});

const detail = (input: Partial<ModelDetail> & { readonly id: string }): ModelDetail => ({
  displayName: '一个模型',
  state: 'published',
  rowVersion: 1,
  updatedAt: '2026-01-01T00:00:00Z',
  tags: [],
  capability: { indexed: 'ok', static: 'ok', wheel: 'ok' },
  groupKey: 'g',
  groupTitle: '一个模型',
  versionLabel: '1.0',
  versionSort: 1,
  versionCount: 1,
  sourceId: 'src-a',
  sourceStatus: 'active',
  ...input,
});

const labels = (items: readonly ModelVersion[]): string[] => items.map((item) => item.versionLabel);

describe('orderVersions', () => {
  it('按 versionSort 降序：1.10 排在 1.9 之前（数值键，不是字符串比较）', () => {
    const items = [
      version({ modelId: 'm-19', versionLabel: '1.9', versionSort: 1_009_000_000 }),
      version({ modelId: 'm-110', versionLabel: '1.10', versionSort: 1_010_000_000 }),
      version({ modelId: 'm-20', versionLabel: '2.0', versionSort: 2_000_000_000 }),
    ];

    expect(labels(orderVersions(items))).toEqual(['2.0', '1.10', '1.9']);
  });

  it('同 versionSort 时按 updatedAt 降序', () => {
    const older: VersionLike = {
      ...version({ modelId: 'm-old', versionLabel: '1.0' }),
      updatedAt: '2026-01-02T00:00:00Z',
    };
    const newer: VersionLike = {
      ...version({ modelId: 'm-new', versionLabel: '1.0' }),
      updatedAt: '2026-03-04T00:00:00Z',
    };

    // 故意把旧的放前面：排序必须把它推到后面，而不是原样返回。
    expect(orderVersions([older, newer]).map((item) => item.modelId)).toEqual(['m-new', 'm-old']);
  });

  it('缺 updatedAt 时保持服务端给的顺序（排序稳定，不臆造次序）', () => {
    const first = version({ modelId: 'm-first', versionLabel: '1.0' });
    const second = version({ modelId: 'm-second', versionLabel: '1.0' });

    expect(orderVersions([first, second]).map((item) => item.modelId)).toEqual(['m-first', 'm-second']);
    expect(orderVersions([second, first]).map((item) => item.modelId)).toEqual(['m-second', 'm-first']);
  });

  it('不修改入参（组件把它当服务端数据用，原地排序会污染 state）', () => {
    const items = [
      version({ modelId: 'm-19', versionLabel: '1.9', versionSort: 1_009_000_000 }),
      version({ modelId: 'm-110', versionLabel: '1.10', versionSort: 1_010_000_000 }),
    ];

    const sorted = orderVersions(items);

    expect(labels(items)).toEqual(['1.9', '1.10']);
    expect(labels(sorted)).toEqual(['1.10', '1.9']);
    expect(sorted).not.toBe(items);
  });
});

describe('pickDefaultVersion', () => {
  it('优先返回 isCurrent 的那一条（入口版本，不一定是"最新版本"）', () => {
    const items = [
      version({ modelId: 'm-20', versionLabel: '2.0', versionSort: 2_000_000_000 }),
      version({ modelId: 'm-10', versionLabel: '1.0', isCurrent: true }),
    ];

    expect(pickDefaultVersion(items)?.modelId).toBe('m-10');
  });

  it('没有 isCurrent 时回落到第一条', () => {
    const items = [
      version({ modelId: 'm-20', versionLabel: '2.0', versionSort: 2_000_000_000 }),
      version({ modelId: 'm-10', versionLabel: '1.0' }),
    ];

    expect(pickDefaultVersion(items)?.modelId).toBe('m-20');
  });

  it('空列表返回 undefined（服务端明确回 [] 是合法的）', () => {
    expect(pickDefaultVersion([])).toBeUndefined();
  });
});

describe('downloadState', () => {
  it('已发布且下载开启 → enabled（渲染按钮）', () => {
    expect(downloadState({ enabled: true, published: true })).toBe('enabled');
  });

  it('已发布但下载关闭 → hidden（403 DOWNLOAD_DISABLED 之后不再显示按钮）', () => {
    expect(downloadState({ enabled: false, published: true })).toBe('hidden');
  });

  it('未发布 → disabled（显示原因而不是按钮；服务端也会按不可见处理）', () => {
    expect(downloadState({ enabled: true, published: false })).toBe('disabled');
    // 未发布优先于未开启：此时描述"为什么不能下载"比描述"不提供下载"更有用。
    expect(downloadState({ enabled: false, published: false })).toBe('disabled');
  });
});

describe('canEditNotes', () => {
  it('编辑者与管理员可以编辑', () => {
    expect(canEditNotes('editor')).toBe(true);
    expect(canEditNotes('admin')).toBe(true);
  });

  it('只读账户与未知角色不可以编辑', () => {
    expect(canEditNotes('viewer')).toBe(false);
    expect(canEditNotes(undefined)).toBe(false);
    expect(canEditNotes('')).toBe(false);
  });
});

describe('versionCountLabel', () => {
  it('多于一个版本时给出徽标文案', () => {
    expect(versionCountLabel(2)).toBe('共 2 个版本');
    expect(versionCountLabel(17)).toBe('共 17 个版本');
  });

  it('单版本与缺失计数不显示徽标', () => {
    expect(versionCountLabel(1)).toBeNull();
    expect(versionCountLabel(0)).toBeNull();
    expect(versionCountLabel(undefined)).toBeNull();
  });
});

describe('notesFieldError', () => {
  const validationError = (details: ApiError['details']): ApiError =>
    new ApiError(422, 'VALIDATION_FAILED', '请求内容不符合要求', 'req-1', details);

  it('422 且 details 指向 notes 时给出输入框下方的提示', () => {
    const message = notesFieldError(validationError([{ field: 'notes', reason: 'too long' }]));

    expect(message).toContain('1000');
  });

  it('不是 422 就绝不提示——即使 details 里恰好有 notes 字段（412 的字段错误别挂到备注框下）', () => {
    const conflict = new ApiError(412, 'PRECONDITION_FAILED', 'resource version conflict', 'req-2', [
      { field: 'notes', reason: 'stale' },
    ]);

    expect(notesFieldError(conflict)).toBeNull();
  });

  it('422 但不是 notes 字段、或不是 422、或不是 API 错误时都不提示', () => {
    expect(notesFieldError(validationError([{ field: 'displayName', reason: 'too long' }]))).toBeNull();
    expect(notesFieldError(new ApiError(412, 'PRECONDITION_FAILED', '版本冲突'))).toBeNull();
    expect(notesFieldError(new Error('boom'))).toBeNull();
    expect(notesFieldError(null)).toBeNull();
  });
});

describe('isCurrentScope（同域校验：迟到响应只能落在发起它的那个版本上）', () => {
  const scopeA: DetailScope = { modelId: 'm-110', sourceId: 'src-a' };

  it('版本与来源根都相同 → 是当前作用域', () => {
    expect(isCurrentScope({ modelId: 'm-110', sourceId: 'src-a' }, scopeA)).toBe(true);
  });

  it('切到别的版本 → 旧作用域失效', () => {
    expect(isCurrentScope({ modelId: 'm-19', sourceId: 'src-a' }, scopeA)).toBe(false);
  });

  it('同一个 modelId 但换了来源根 → 旧作用域失效（下载开关按来源根分开记）', () => {
    expect(isCurrentScope({ modelId: 'm-110', sourceId: 'src-b' }, scopeA)).toBe(false);
  });

  it('任一方的来源根未知（详情还没落地 / 已切走）→ 不算当前，宁可丢一次响应也不写错版本', () => {
    expect(isCurrentScope(null, scopeA)).toBe(false);
    expect(isCurrentScope({ modelId: 'm-110', sourceId: null }, scopeA)).toBe(false);
    expect(isCurrentScope(scopeA, null)).toBe(false);
  });
});

describe('shouldWriteBackSavedDetail（保存备注的响应只能写回发起保存的那个版本）', () => {
  const saved: DetailScope = { modelId: 'm-110', sourceId: 'src-a' };

  it('同版本、仍是当前版本 → 写回', () => {
    expect(
      shouldWriteBackSavedDetail({ savedForScope: saved, currentScope: saved, responseModelId: 'm-110' }),
    ).toBe(true);
  });

  it('保存中切走了版本 → 即使响应属于发起保存的版本也不写回', () => {
    expect(
      shouldWriteBackSavedDetail({
        savedForScope: saved,
        currentScope: { modelId: 'm-19', sourceId: 'src-a' },
        responseModelId: 'm-110',
      }),
    ).toBe(false);
  });

  it('响应 id 与发起保存时不一致 → 不写回', () => {
    expect(
      shouldWriteBackSavedDetail({ savedForScope: saved, currentScope: saved, responseModelId: 'm-19' }),
    ).toBe(false);
  });

  it('保存中切版本：旧版本的 PATCH 响应晚于新版本详情落地，不得把标题/高亮/下载目标拽回旧版本', async () => {
    const deferred = <T,>() => {
      let resolve!: (value: T) => void;
      const promise = new Promise<T>((done) => {
        resolve = done;
      });
      return { promise, resolve };
    };

    // 页面状态的最小模型：currentModelId 是路由，detailModelId 是写回后的 detail。
    let currentScope: DetailScope = { modelId: 'm-110', sourceId: 'src-a' };
    let detailModelId = 'm-110';
    const savedForScope = currentScope; // 发起保存时记下的版本

    const patchResponse = deferred<string>();
    const versionDetail = deferred<string>();

    const applyPatch = patchResponse.promise.then((nextId) => {
      if (!shouldWriteBackSavedDetail({ savedForScope, currentScope, responseModelId: nextId })) {
        return;
      }
      detailModelId = nextId;
    });
    const applyLoad = versionDetail.promise.then((nextId) => {
      detailModelId = nextId;
    });

    // 用户点保存后立刻切到 1.9：路由先变，新版本详情先落地，旧版本的 PATCH 响应最后才到。
    currentScope = { modelId: 'm-19', sourceId: 'src-a' };
    versionDetail.resolve('m-19');
    await applyLoad;
    patchResponse.resolve('m-110');
    await applyPatch;

    expect(currentScope.modelId).toBe('m-19');
    expect(detailModelId).toBe('m-19');
  });
});

describe('mergeSavedDetail（PATCH 响应缺 versions 时保留已有版本列表）', () => {
  const versions = [
    version({ modelId: 'm-110', versionLabel: '1.10', versionSort: 1_010_000_000 }),
    version({ modelId: 'm-19', versionLabel: '1.9', versionSort: 1_009_000_000, isCurrent: true }),
  ];

  it('响应不含 versions 键 → 沿用上一份列表（否则保存一次备注，版本面板整块消失）', () => {
    const previous = detail({ id: 'm-110', notes: '旧备注', versions });
    const next = detail({ id: 'm-110', notes: '新备注' });

    const merged = mergeSavedDetail(previous, next);

    expect(merged.notes).toBe('新备注');
    expect(merged.versions).toBe(versions);
  });

  it('响应明确给出 versions（包括空数组）→ 以响应为准，不拿旧列表去覆盖服务端的判断', () => {
    const previous = detail({ id: 'm-110', versions });

    expect(mergeSavedDetail(previous, detail({ id: 'm-110', versions: [] })).versions).toEqual([]);
  });

  it('不修改入参（detail 是 state 里的服务端数据）', () => {
    const previous = detail({ id: 'm-110', versions });

    mergeSavedDetail(previous, detail({ id: 'm-110' }));

    expect(previous.versions).toBe(versions);
    expect(previous.versions).toHaveLength(2);
  });
});

describe('serverNotesChanged（本地草稿遮蔽服务端新值时必须说一句）', () => {
  it('同版本、服务端值变了、且有本地草稿 → 需要提示', () => {
    expect(serverNotesChanged({ seenServerNotes: '旧备注', serverNotes: '别人刚写的', hasLocalDraft: true })).toBe(true);
  });

  it('没有本地草稿 → 不提示（界面直接显示服务端新值，用户看得见）', () => {
    expect(serverNotesChanged({ seenServerNotes: '旧备注', serverNotes: '别人刚写的', hasLocalDraft: false })).toBe(false);
  });

  it('第一次见到该版本（没有基准）→ 不提示', () => {
    expect(serverNotesChanged({ seenServerNotes: null, serverNotes: '服务端备注', hasLocalDraft: true })).toBe(false);
  });

  it('服务端值没变 → 不提示', () => {
    expect(serverNotesChanged({ seenServerNotes: '同一份', serverNotes: '同一份', hasLocalDraft: true })).toBe(false);
  });

  it('服务端把备注清空也算变化（undefined 与空串同义）', () => {
    expect(serverNotesChanged({ seenServerNotes: '旧备注', serverNotes: undefined, hasLocalDraft: true })).toBe(true);
    expect(serverNotesChanged({ seenServerNotes: '旧备注', serverNotes: '', hasLocalDraft: true })).toBe(true);
  });

  it('提示文案同时说明"你的草稿还在"与"保存会覆盖"，不让用户以为没变化', () => {
    expect(SERVER_NOTES_CHANGED_NOTICE).toContain('服务端备注已更新');
    expect(SERVER_NOTES_CHANGED_NOTICE).toContain('保存');
  });
});

describe('resolveNotesDraft（备注草稿按 modelId 保留）', () => {
  it('有草稿时用草稿（切走再切回不丢）', () => {
    const drafts = new Map([['m-19', '写了一半的备注']]);

    expect(resolveNotesDraft(drafts, 'm-19', '服务端的备注')).toBe('写了一半的备注');
  });

  it('没有草稿时用服务端值；服务端也没有就是空串', () => {
    expect(resolveNotesDraft(new Map(), 'm-110', '服务端的备注')).toBe('服务端的备注');
    expect(resolveNotesDraft(new Map(), 'm-110', undefined)).toBe('');
  });
});

describe('downloadErrorMessage（下载分支的专属文案）', () => {
  it('409 → 来源不可用或已停用', () => {
    const message = downloadErrorMessage(new ApiError(409, 'SOURCE_UNAVAILABLE', 'conflict'));

    expect(message).toContain('来源不可用');
  });

  it('413 → 包超过大小上限', () => {
    const message = downloadErrorMessage(new ApiError(413, 'PAYLOAD_TOO_LARGE', 'too large'));

    expect(message).toContain('大小上限');
  });

  it('其它错误返回 null，交给通用错误描述（不复制共享文案）', () => {
    expect(downloadErrorMessage(new ApiError(404, 'NOT_FOUND', 'missing'))).toBeNull();
    expect(downloadErrorMessage(new Error('boom'))).toBeNull();
    expect(downloadErrorMessage(null)).toBeNull();
  });
});
