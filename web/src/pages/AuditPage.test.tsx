// @vitest-environment jsdom
/**
 * 审计页的续页回归测试：审计是**最新在前**，没有游标就只能看第一页，
 * 更早的 policy.set / source.rename 永远翻不到（事后追责断链）。
 */

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import type { AuditEvent } from '../api/client';

const mocks = vi.hoisted(() => ({ listAudit: vi.fn() }));
vi.mock('../api/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../api/client')>();
  return { ...actual, api: { ...actual.api, ...mocks } };
});

import { AuditPage } from './AuditPage';

function event(id: string, action: string): AuditEvent {
  return { id, action, objectType: 'tag', objectId: 't1', at: '2026-01-01T00:00:00Z' };
}

beforeEach(() => {
  mocks.listAudit.mockResolvedValue({ items: [event('a1', 'policy.set')], nextCursor: 'c1' });
});

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe('AuditPage 分页', () => {
  it('有游标时可加载更早，并追加而不是替换', async () => {
    mocks.listAudit
      .mockResolvedValueOnce({ items: [event('a1', 'policy.set')], nextCursor: 'c1' })
      .mockResolvedValueOnce({ items: [event('a0', 'source.rename')], nextCursor: null });

    render(<AuditPage onSessionExpired={() => {}} />);
    expect(await screen.findByText('policy.set')).toBeTruthy();

    fireEvent.click(await screen.findByRole('button', { name: /加载更早的审计/ }));

    await waitFor(() => expect(screen.getByText('source.rename')).toBeTruthy());
    expect(screen.getByText('policy.set')).toBeTruthy();
    expect(mocks.listAudit).toHaveBeenNthCalledWith(2, expect.anything(), 'c1', expect.any(Number));
    await waitFor(() => expect(screen.getByText(/已加载全部 2 条/)).toBeTruthy());
  });

  it('没有游标时说明已加载全部', async () => {
    mocks.listAudit.mockResolvedValue({ items: [event('a1', 'policy.set')], nextCursor: null });
    render(<AuditPage onSessionExpired={() => {}} />);
    expect(await screen.findByText(/已加载全部 1 条/)).toBeTruthy();
  });
});
