/**
 * 下载响应里 `Content-Disposition` 的解析（纯函数，node 单测覆盖）。
 *
 * 服务端按 RFC 6266 同时下发两种写法：
 *
 *     attachment; filename="____1.9.zip"; filename*=UTF-8''%E6%A8%A1%E5%9E%8B_1.9.zip
 *
 * `filename` 是只含可打印 ASCII 的兜底（中文被替换成 `_`），`filename*` 才是 UTF-8 原名。
 * 所以必须**先**看 `filename*`，只在它缺失、charset 不是 UTF-8 或编码非法时才回落到
 * `filename`——反过来做，用户会得到 `____1.9.zip` 这种"内容对、名字错"的文件。
 */

/**
 * 取出附件文件名；没有可用名字时返回 null（调用方自己兜底）。
 *
 * 会做三件"防御"的事，因为这段名字最终会进 `<a download>`：
 * 1. 宽容解百分号编码——服务端转义过一次，重复转义或用户改名都可能带来非法序列；
 * 2. 只保留最后一段路径，避免 `../` 形式的文件名把浏览器引导到别处；
 * 3. 去掉控制字符，避免把响应头内容原样带进 UI/终端。
 */
export function parseAttachmentFilename(header: string | null | undefined): string | null {
  if (!header) {
    return null;
  }
  const extended = parseExtendedFilename(header);
  if (extended !== null) {
    return extended;
  }
  // `filename*=` 里带 `*`，这里的 `filename=` 不会误匹配它（`=` 必须紧跟 `filename`）。
  const match = /filename=(?:"([^"]*)"|([^;]*))/i.exec(header);
  const raw = (match?.[1] ?? match?.[2] ?? '').trim();
  if (raw.length === 0) {
    return null;
  }
  return cleanFilename(decodePercent(raw));
}

/**
 * RFC 5987 的 `filename*=charset'lang'<pct-encoded>`。
 *
 * 只采信 UTF-8：其它字符集要按各自的解码规则还原，我们没实现，猜错会得到乱码名；
 * 回落到服务端给的 ASCII 兜底更诚实。
 */
function parseExtendedFilename(header: string): string | null {
  const match = /filename\*\s*=\s*([^;]+)/i.exec(header);
  if (!match) {
    return null;
  }
  const value = (match[1] ?? '').trim().replace(/^"(.*)"$/, '$1');
  const separator = value.indexOf("''");
  if (separator < 0) {
    return null;
  }
  const charset = value.slice(0, separator).trim().toLowerCase();
  if (charset !== 'utf-8') {
    return null;
  }
  try {
    const decoded = decodeURIComponent(value.slice(separator + 2));
    return decoded.length > 0 ? cleanFilename(decoded) : null;
  } catch {
    // 非法百分号编码 → 交给 filename= 兜底，不抛异常打断下载。
    return null;
  }
}

/** 去掉控制字符后只保留最后一段路径名（防 `../`、防 Windows 盘符）。 */
function cleanFilename(value: string): string | null {
  // eslint-disable-next-line no-control-regex -- 意图就是剔除控制字符。
  const cleaned = value.replace(/[\u0000-\u001f\u007f]/g, '');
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
