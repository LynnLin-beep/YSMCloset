/**
 * 详情页/列表页的版本与下载展示逻辑（纯函数，node 单测直接覆盖，不依赖 DOM）。
 *
 * 这里只做"怎么显示"的判定，不复制服务端的权限与可见性规则：
 * 可见集合、能否编辑、下载开关都由服务端判定，前端只把结果映射成状态。
 */

import { ApiError } from '../../api/client';
import type { components } from '../../api/schema';

export type ModelVersion = components['schemas']['ModelVersion'];

/**
 * 版本行的展示视图。
 *
 * 冻结契约里的 `ModelVersion`（GET /models/{id}/versions）**没有** `updatedAt`：
 * 同 versionSort 的先后由服务端按 `updated_at DESC` 给出。因此客户端排序只在真的
 * 拿到该字段时才用它兜底，拿不到就保持服务端顺序——否则会拿假默认值（空串/0）
 * 去"重排"，把服务端已经正确的次序打乱。
 */
export type VersionLike = ModelVersion & { readonly updatedAt?: string };

/**
 * 版本列表排序：versionSort 降序，同值按 updatedAt 降序。
 *
 * 为什么不直接用服务端顺序：详情页可能把 `detail.versions` 与本地选中的版本合并渲染，
 * 而 `Array.prototype.sort` 在 V8 上是稳定排序，所以这一步对已排好的输入是幂等的，
 * 只在输入真的乱序时才改变次序。
 */
export function orderVersions<T extends VersionLike>(items: readonly T[]): T[] {
  return [...items].sort((a, b) => {
    if (a.versionSort !== b.versionSort) {
      return b.versionSort - a.versionSort;
    }
    const left = a.updatedAt ?? '';
    const right = b.updatedAt ?? '';
    if (left === right) {
      return 0; // 两者都缺（或同值）→ 稳定排序保留服务端次序。
    }
    // ISO-8601 时间戳的字典序与时间序一致，无需解析成 Date。
    return left < right ? 1 : -1;
  });
}

/**
 * 默认选中的版本：优先 isCurrent（用户从哪条正文进来就停在哪条），否则第一条（最新）。
 *
 * 注意 isCurrent 是"请求里的入口版本"，不是"最新版本"——详情页的预览必须与入口一致，
 * 否则用户点进 1.0 却看到 2.0 的预览。
 */
export function pickDefaultVersion<T extends VersionLike>(items: readonly T[]): T | undefined {
  return items.find((item) => item.isCurrent) ?? items[0];
}

export type DownloadState = 'enabled' | 'disabled' | 'hidden';

/**
 * 下载按钮的三种形态：
 * - enabled：已发布且下载开着 → 渲染按钮；
 * - disabled：未发布 → 渲染原因文本（服务端也会按不可见处理，给按钮只会换来 404）；
 * - hidden：下载未开启（服务端 403 DOWNLOAD_DISABLED）→ 连按钮一起藏掉，只留一行说明。
 *
 * 未发布优先于未开启：对未发布的版本，"还没发布"比"本机不提供下载"更接近事实。
 */
export function downloadState(args: { readonly enabled: boolean; readonly published: boolean }): DownloadState {
  if (!args.published) {
    return 'disabled';
  }
  return args.enabled ? 'enabled' : 'hidden';
}

/**
 * 备注编辑权限：编辑者及以上。
 *
 * 与服务端 `domain.Principal.IsEditor()`（editor || admin）同构。这只是"是否显示输入框"，
 * 真正的授权判定仍在服务端；隐藏输入框不是安全边界。
 */
export function canEditNotes(role: string | undefined): boolean {
  return role === 'editor' || role === 'admin';
}

/**
 * 列表卡片的版本数徽标文案：只有多于一个版本才值得说"共 N 个版本"。
 *
 * 1 个版本时这一行没有信息量（每张卡都是 1），反而挤掉了备注摘要。
 */
export function versionCountLabel(count: number | undefined): string | null {
  return typeof count === 'number' && count > 1 ? `共 ${count} 个版本` : null;
}

/**
 * 把 422 的字段错误映射成备注输入框下方的一行提示。
 *
 * 只认 `field === "notes"`：把 displayName 之类的错误挂到备注框下会误导用户。
 * 非 422、非 API 错误、或 details 指向其它字段时返回 null，由调用方走通用错误展示。
 */
export function notesFieldError(error: unknown): string | null {
  if (!(error instanceof ApiError) || error.status !== 422) {
    return null;
  }
  const errors = (error.details ?? []).filter((detail) => detail?.field === 'notes');
  if (errors.length === 0) {
    return null;
  }
  const reason = errors[0]?.reason;
  // 契约里 notes 唯一的 422 原因是超长（maxLength 1000）；未知 reason 原样带上，便于排查。
  return reason === 'too long' || reason === undefined ? '备注最多 1000 个字符' : `备注不符合要求（${reason}）`;
}

/**
 * 保存备注的响应是否还能写回详情状态。
 *
 * 三个条件缺一不可：
 * - 响应确实属于发起保存的那个版本（`responseModelId`）；
 * - 发起保存时所在版本仍是当前路由版本（用户没在保存途中切走）；
 * - 发起保存的版本就是当前版本（同上，用入参显式表达，读代码的人不必回溯调用点）。
 *
 * 为什么必须判：PATCH 从发出到返回要跨一次网络往返，用户完全可能在这期间点开另一个版本。
 * 若照写 `setDetail(next)`，旧版本的标题、版本高亮和下载目标会被拽回切走之前——
 * 界面上看着"版本切回去了"，实际路由还停在新版本，点下载就下错包。
 */
export function shouldWriteBackSavedDetail(args: {
  readonly savedForModelId: string;
  readonly currentModelId: string | null;
  readonly responseModelId: string;
}): boolean {
  return args.responseModelId === args.savedForModelId && args.currentModelId === args.savedForModelId;
}

/**
 * 备注草稿的来源：有本地草稿用草稿，否则用服务端值。
 *
 * 草稿按 modelId 存，切走再切回不丢——用户常常是"去另一个版本对一下再回来接着写"，
 * 每次都清空等同于让他重打一遍。
 */
export function resolveNotesDraft(
  drafts: ReadonlyMap<string, string>,
  modelId: string,
  serverNotes: string | undefined,
): string {
  const draft = drafts.get(modelId);
  if (draft !== undefined) {
    return draft;
  }
  return serverNotes ?? '';
}

/**
 * 下载失败时的专属文案；null 表示"没有专属说法，用通用错误描述"。
 *
 * 下载的 409/413 语义与其它端点不同（前者是"来源不可用"，后者是"包太大"），
 * 通用文案会把它说成"数据已变化，请刷新"这类误导性提示。只在这里映射，
 * 不去改共享的 describeError——那会影响审计、审核等所有页面。
 */
export function downloadErrorMessage(error: unknown): string | null {
  if (!(error instanceof ApiError)) {
    return null;
  }
  if (error.status === 409) {
    return '来源不可用或已停用（SOURCE_UNAVAILABLE），暂时无法下载。';
  }
  if (error.status === 413) {
    return '包超过大小上限（PAYLOAD_TOO_LARGE），请联系管理员调整上限。';
  }
  return null;
}
