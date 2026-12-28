// @vitest-environment jsdom
/**
 * 元数据编辑器的组件级测试（api client 全部 mock）。
 *
 * 为什么需要这一层：`metadata.test.ts` 证明"该发什么"，但"点保存到底发了没有、
 * 带的是哪一版的 If-Match、412 有没有被当成保存失败"只有真渲染才看得见。
 */

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { ApiError, type ModelDetail } from '../../api/client';

const mocks = vi.hoisted(() => ({
  patchModel: vi.fn(),
  suggest: vi.fn(),
  classifyModel: vi.fn(),
  getModel: vi.fn(),
}));

vi.mock('../../api/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../api/client')>();
  return { ...actual, api: { ...actual.api, ...mocks } };
});

import { MetadataEditor } from './MetadataEditor';

const detail = (input: Partial<ModelDetail> = {}): ModelDetail => ({
  id: 'mdl-1',
  displayName: '初音未来',
  state: 'published',
  rowVersion: 7,
  updatedAt: '2026-01-01T00:00:00Z',
  tags: [
    { id: 'tag-author', type: 'author', name: 'Miku', canonical: 'miku' },
    { id: 'tag-rating', type: 'rating', name: 'all-ages', canonical: 'all-ages' },
  ],
  capability: { indexed: 'ok', static: 'ok', wheel: 'ok' },
  groupKey: 'g',
  groupTitle: '初音未来',
  sourceId: 'src-a',
  sourceStatus: 'active',
  versionLabel: '1.0',
  versionSort: 1,
  versionCount: 1,
  ...input,
});

function renderEditor(input: Partial<ModelDetail> = {}, role = 'editor') {
  const onSaved = vi.fn();
  const onConflict = vi.fn();
  const onSessionExpired = vi.fn();
  render(
    <MetadataEditor
      detail={detail(input)}
      role={role}
      onSaved={onSaved}
      onConflict={onConflict}
      onSessionExpired={onSessionExpired}
    />,
  );
  return { onSaved, onConflict, onSessionExpired };
}

beforeEach(() => {
  mocks.patchModel.mockImplementation(async (_id: string, _patch: unknown, _etag: string) =>
    detail({ displayName: '新名字', rowVersion: 8, tags: [] }),
  );
  mocks.suggest.mockResolvedValue([
    { tagId: 'tag-cc', type: 'custom', name: 'cc', count: 3 },
  ]);
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe('MetadataEditor', () => {
  it('只读角色看不到编辑控件', () => {
    renderEditor({}, 'viewer');
    expect(screen.queryByLabelText('显示名')).toBeNull();
    expect(screen.getByText(/需要编辑者权限/)).toBeTruthy();
  });

  it('没有改动时保存按钮不可用（每保存一次都会推进 rowVersion）', () => {
    renderEditor();
    const save = screen.getByRole('button', { name: '保存' }) as HTMLButtonElement;
    expect(save.disabled).toBe(true);
    expect(screen.getByText('没有改动')).toBeTruthy();
  });

  it('改名后保存：带正确的 If-Match 与 displayName', async () => {
    const { onSaved } = renderEditor();
    fireEvent.change(screen.getByLabelText('显示名'), { target: { value: '  新名字  ' } });
    fireEvent.click(screen.getByRole('button', { name: '保存' }));

    await waitFor(() => expect(mocks.patchModel).toHaveBeenCalledTimes(1));
    const [id, patch, etag] = mocks.patchModel.mock.calls[0] as [string, unknown, string];
    expect(id).toBe('mdl-1');
    expect(patch).toEqual({ displayName: '新名字' });
    expect(etag).toBe('"m-mdl-1-7"');
    expect(onSaved).toHaveBeenCalledTimes(1);
  });

  it('受控标签（年龄分级）的移除按钮禁用并说明原因', () => {
    renderEditor();
    const remove = screen.getByRole('button', { name: '移除标签 all-ages' }) as HTMLButtonElement;
    expect(remove.disabled).toBe(true);
    expect(remove.getAttribute('title')).toContain('审核');
    // 普通标签可以移除。
    expect((screen.getByRole('button', { name: '移除标签 Miku' }) as HTMLButtonElement).disabled).toBe(false);
  });

  it('联想里点选标签后保存，带 addTags', async () => {
    renderEditor();
    fireEvent.change(screen.getByLabelText(/添加标签/), { target: { value: 'cc' } });
    const option = await screen.findByRole('button', { name: 'cc' });
    fireEvent.click(option);

    await waitFor(() => expect(screen.getByText('待添加')).toBeTruthy());
    fireEvent.click(screen.getByRole('button', { name: '保存' }));

    await waitFor(() => expect(mocks.patchModel).toHaveBeenCalledTimes(1));
    expect((mocks.patchModel.mock.calls[0] as [string, unknown, string])[1]).toEqual({ addTags: ['tag-cc'] });
  });

  it('412 提示并发冲突并交给调用方刷新，而不是显示"保存失败"', async () => {
    mocks.patchModel.mockRejectedValue(new ApiError(412, 'PRECONDITION_FAILED', 'stale'));
    const { onConflict, onSaved } = renderEditor();

    fireEvent.change(screen.getByLabelText('显示名'), { target: { value: '新名字' } });
    fireEvent.click(screen.getByRole('button', { name: '保存' }));

    await waitFor(() => expect(onConflict).toHaveBeenCalledTimes(1));
    expect(onSaved).not.toHaveBeenCalled();
    expect(screen.getByText(/已被其他人修改/)).toBeTruthy();
  });

  it('AI 智能分类返回建议后可一键加入待添加并保存', async () => {
    mocks.classifyModel.mockResolvedValue({
      modelId: 'mdl-1',
      displayName: '初音未来',
      confidence: 0.92,
      reason: 'matched texture and filename',
      matchedTags: [{ id: 'tag-vocaloid', type: 'work', name: 'Vocaloid' }],
      suggestedNewTags: [{ type: 'character', name: 'Hatsune Miku' }],
      appliedTags: [],
      applied: false,
      usedVision: true,
    });

    renderEditor({}, 'editor');
    fireEvent.click(screen.getByRole('button', { name: 'AI 智能分类' }));

    await waitFor(() =>
      expect(mocks.classifyModel).toHaveBeenCalledWith('mdl-1', { apply: false }, expect.any(AbortSignal)),
    );
    expect(await screen.findByText(/置信度 92%/)).toBeTruthy();
    expect(screen.getByText(/多模态贴图/)).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: '全部加入待添加' }));
    await waitFor(() => expect(screen.getByText('待添加')).toBeTruthy());

    fireEvent.click(screen.getByRole('button', { name: '保存' }));
    await waitFor(() => expect(mocks.patchModel).toHaveBeenCalledTimes(1));
    expect((mocks.patchModel.mock.calls[0] as [string, unknown, string])[1]).toEqual({ addTags: ['tag-vocaloid'] });
  });

  it('未配置 AI 分类器时（503 AI_NOT_CONFIGURED）展示友好提示', async () => {
    mocks.classifyModel.mockRejectedValue(new ApiError(503, 'AI_NOT_CONFIGURED', 'AI classifier is not configured'));
    renderEditor({}, 'editor');
    fireEvent.click(screen.getByRole('button', { name: 'AI 智能分类' }));
    expect(await screen.findByText(/服务端未配置 AI 分类器/)).toBeTruthy();
  });
});
