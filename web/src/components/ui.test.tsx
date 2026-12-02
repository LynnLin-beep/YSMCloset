// @vitest-environment jsdom
/**
 * 共享展示组件的最小回归：错误横幅要给出可复制的**请求 ID**。
 *
 * 没有它，用户报障时运维只能在日志里按时间窗捞（服务端日志是按 requestId 索引的）。
 */

import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it } from 'vitest';

import { ApiError } from '../api/client';
import { ErrorBanner } from './ui';

afterEach(cleanup);

describe('ErrorBanner', () => {
  it('显示服务端给的请求 ID', () => {
    render(<ErrorBanner error={new ApiError(500, 'INTERNAL', 'boom', 'req-abc123')} />);
    expect(screen.getByText('req-abc123')).toBeTruthy();
  });

  it('网络错误（没有请求 ID）时只显示文案', () => {
    render(<ErrorBanner error={new Error('网络不可达')} />);
    expect(screen.getByText('网络不可达')).toBeTruthy();
    expect(screen.queryByText(/请求 ID/)).toBeNull();
  });
});
