/**
 * 下载响应里 `Content-Disposition` 的解析（纯函数，node 单测覆盖）。
 *
 * httpapi 用 `attachment; filename="<url.PathEscape(name)>"` 下发文件名，所以这里必须
 * 解开百分号编码，否则用户会保存成 `%E6%A8%A1%E5%9E%8B_1.0.zip` 这种名字。
 */

/**
 * 取出附件文件名；没有可用名字时返回 null（调用方自己兜底）。
 *
 * 会做三件"防御"的事，因为这段名字最终会进 `<a download>`：
 * 1. 宽容解百分号编码——服务端已经转义过一次，重复转义或用户改名都可能带来非法序列；
 * 2. 只保留最后一段路径，避免 `../` 形式的文件名把浏览器引导到别处；
 * 3. 去掉控制字符，避免把响应头内容原样带进 UI/终端。
 */
export function parseAttachmentFilename(header: string | null | undefined): string | null {
  if (!header) {
    return null;
  }
  // `filename*=` 是 RFC 5987 的扩展形式（本服务不用），正则里的 `filename=` 天然不会匹配它。
  const match = /filename=(?:"([^"]*)"|([^;]*))/i.exec(header);
  const raw = (match?.[1] ?? match?.[2] ?? '').trim();
  if (raw.length === 0) {
    return null;
  }
  const decoded = decodePercent(raw);
  // eslint-disable-next-line no-control-regex -- 意图就是剔除控制字符。
  const cleaned = decoded.replace(/[\u0000-\u001f\u007f]/g, '');
  const segments = cleaned.split(/[\\/]/).filter((segment) => segment.length > 0);
  const base = segments[segments.length - 1] ?? '';
  return base.length > 0 ? base : null;
}

function decodePercent(value: string): string {
  try {
    return decodeURIComponent(value);
  } catch {
    // 非法转义（如 `100%broken.zip`）按原文使用：宁可名字难看，也不要抛异常打断下载。
    return value;
  }
}
