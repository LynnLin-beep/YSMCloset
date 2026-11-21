import { describe, expect, it } from 'vitest';

import { parseAttachmentFilename } from './package';

describe('parseAttachmentFilename', () => {
  it('解出并还原服务端百分号编码的文件名（httpapi 用 url.PathEscape）', () => {
    // "模型_1.10.zip" 的 PathEscape 结果。
    const header = 'attachment; filename="%E6%A8%A1%E5%9E%8B_1.10.zip"';

    expect(parseAttachmentFilename(header)).toBe('模型_1.10.zip');
  });

  it('不带编码的普通文件名原样返回（含 quotes 外的其它参数）', () => {
    expect(parseAttachmentFilename('attachment; filename="plain.yar"')).toBe('plain.yar');
    expect(parseAttachmentFilename('attachment; filename=miku.zip; size=42')).toBe('miku.zip');
    expect(parseAttachmentFilename('ATTACHMENT; FILENAME="miku.zip"')).toBe('miku.zip');
  });

  it('没有 filename 参数时返回 null（调用方自己决定兜底名）', () => {
    expect(parseAttachmentFilename(null)).toBeNull();
    expect(parseAttachmentFilename(undefined)).toBeNull();
    expect(parseAttachmentFilename('')).toBeNull();
    expect(parseAttachmentFilename('attachment')).toBeNull();
    expect(parseAttachmentFilename('attachment; filename=""')).toBeNull();
  });

  it('非法百分号编码不抛异常，按原文返回', () => {
    expect(parseAttachmentFilename('attachment; filename="100%broken.zip"')).toBe('100%broken.zip');
  });

  it('只保留最后一段路径，避免服务端名字把下载指到别处', () => {
    expect(parseAttachmentFilename('attachment; filename="../../etc/passwd"')).toBe('passwd');
    expect(parseAttachmentFilename('attachment; filename="..%2F..%2Fevil.zip"')).toBe('evil.zip');
    expect(parseAttachmentFilename('attachment; filename="C:\\windows\\evil.zip"')).toBe('evil.zip');
  });

  it('去掉控制字符（响应头拼接/终端转义）', () => {
    expect(parseAttachmentFilename('attachment; filename="a\u0000b\u001bc.zip"')).toBe('abc.zip');
  });
});

describe('parseAttachmentFilename（RFC 6266 双写法）', () => {
  // 服务端现在同时给 ASCII 兜底与 UTF-8 原名（internal/httpapi/download.go 的 contentDisposition）。
  const dual = `attachment; filename="____1.9.zip"; filename*=UTF-8''%E6%A8%A1%E5%9E%8B_1.9.zip`;
  const starredOnly = `attachment; filename*=UTF-8''%E6%A8%A1%E5%9E%8B_1.9.zip`;

  it('双写法取 filename*（UTF-8 原名），不取 filename 的 ASCII 兜底', () => {
    expect(parseAttachmentFilename(dual)).toBe('模型_1.9.zip');
  });

  it('只有 filename= 时取它（旧客户端/旧服务端的头）', () => {
    expect(parseAttachmentFilename('attachment; filename="model_a.zip"')).toBe('model_a.zip');
    expect(parseAttachmentFilename('attachment; filename="%E6%A8%A1%E5%9E%8B_1.10.zip"')).toBe('模型_1.10.zip');
  });

  it('只有 filename* 时取它（没有兜底可回落）', () => {
    expect(parseAttachmentFilename(starredOnly)).toBe('模型_1.9.zip');
  });

  it('charset 大小写不敏感，且非 UTF-8 的 filename* 不被采信（回落到 filename）', () => {
    expect(parseAttachmentFilename(`attachment; filename*=utf-8''%E6%A8%A1%E5%9E%8B.zip`)).toBe('模型.zip');
    expect(parseAttachmentFilename(`attachment; filename="fallback.zip"; filename*=iso-8859-1''%E9.zip`)).toBe(
      'fallback.zip',
    );
  });

  it('filename* 的百分号编码非法时不抛异常，回落到 filename', () => {
    expect(parseAttachmentFilename(`attachment; filename="fallback.zip"; filename*=UTF-8''100%broken.zip`)).toBe(
      'fallback.zip',
    );
  });
});
