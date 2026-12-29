/**
 * YSMCloset REST 客户端（/api/v1）。
 *
 * 约束：
 * - 类型来自 `src/api/schema.d.ts`（由 `pnpm gen:api` 从 api/openapi.yaml 生成），不手写重复 DTO。
 * - 前端不复制权限规则：是否可见、能否编辑、审计内容裁剪全部由服务端判定，客户端只渲染 200/403/404 等结果。
 * - 只访问同源 `/api/v1`；不加载模型声明的任何远程 URL，预览资源一律用服务端给出的逻辑资源 ID。
 * - 写请求携带 `X-CSRF-Token`（来自同源非 HttpOnly Cookie `ysmcloset_csrf`，双提交模式），并依赖服务端 Origin 校验。
 */

import type { components } from './schema';
import { parseAttachmentFilename } from './package';
import { parsePreviewIR, type PreviewIR } from '../viewer/ir';
import type { FacetSelection } from '../features/search/facets';
import { buildSearchParams } from '../features/search/facets';

export type Account = components['schemas']['Account'];
export type ModelSummary = components['schemas']['ModelSummary'];
export type ModelDetail = components['schemas']['ModelDetail'];
export type ModelVersion = components['schemas']['ModelVersion'];
export type ModelVersionList = components['schemas']['ModelVersionList'];
export type SearchPage = components['schemas']['SearchPage'];
export type TagSuggestion = components['schemas']['TagSuggestion'];
export type Tag = components['schemas']['Tag'];
export type TagType = components['schemas']['TagType'];
export type ReviewItem = components['schemas']['ReviewItem'];
/**
 * 审核条目。契约里 `version` 是**可选**字段（它等于模型的 row_version，供
 * PATCH /admin/reviews/{rev} 的 If-Match 使用），而 httpapi 总是会输出它。
 * 这里收窄成必需：否则每次构造 `"r-<rev>-<version>"` 都要写非空断言，
 * 一旦后端漏字段就会把 `"r-rev-undefined"` 发出去（412 而不是明确的错误）。
 */
export type ReviewQueueItem = Omit<ReviewItem, 'version'> & { readonly version: number };

/** 待审队列的一页：`nextCursor` 为 null 表示已到末页。 */
export interface ReviewPageResult {
  readonly items: ReviewQueueItem[];
  readonly nextCursor: string | null;
}
export type ReviewDecision = components['schemas']['ReviewDecision'];
export type User = components['schemas']['User'];
export type Group = components['schemas']['Group'];
export type TagPolicy = components['schemas']['TagPolicy'];
export type FilenameSyncReport = components['schemas']['FilenameSyncReport'];
export type FilenameSyncEntry = components['schemas']['FilenameSyncEntry'];
export type PolicyImpact = components['schemas']['PolicyImpact'];
export type AuditEvent = components['schemas']['AuditEvent'];
export type Root = components['schemas']['Root'];
export type JobView = components['schemas']['JobView'];
export type PatchRequest = components['schemas']['PatchRequest'];
export type BulkTagRequest = components['schemas']['BulkTagRequest'];
export type BulkTagResult = components['schemas']['BulkTagResult'];
export type ClassifyRequest = components['schemas']['ClassifyRequest'];
export type ClassifyTagRef = components['schemas']['ClassifyTagRef'];
export type ClassifyResult = components['schemas']['ClassifyResult'];
export type CreateUserRequest = components['schemas']['CreateUserRequest'];
export type UpdateUserRequest = components['schemas']['UpdateUserRequest'];

export const API_BASE = '/api/v1';
/** 双提交 CSRF Cookie 名（服务端下发；HttpOnly 会话 Cookie 为 `ysmcloset_session`）。 */
export const CSRF_COOKIE = 'ysmcloset_csrf';

export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  readonly requestId: string;
  readonly details: components['schemas']['Error']['details'];

  constructor(
    status: number,
    code: string,
    message: string,
    requestId = '',
    details?: components['schemas']['Error']['details'],
  ) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.code = code;
    this.requestId = requestId;
    this.details = details;
  }
}

export function isApiError(value: unknown): value is ApiError {
  return value instanceof ApiError;
}

function readCookie(name: string): string | null {
  if (typeof document === 'undefined') {
    return null;
  }
  const prefix = `${name}=`;
  for (const part of document.cookie.split(';')) {
    const cookie = part.trim();
    if (cookie.startsWith(prefix)) {
      const raw = cookie.slice(prefix.length);
      try {
        return decodeURIComponent(raw);
      } catch {
        return raw;
      }
    }
  }
  return null;
}

export interface RequestOptions {
  readonly query?: URLSearchParams;
  readonly body?: unknown;
  readonly ifMatch?: string;
  readonly signal?: AbortSignal;
  readonly accept?: string;
}

/** 源包下载结果：字节、浏览器应使用的文件名（已解转义）、字节数。 */
export interface PackageDownload {
  readonly blob: Blob;
  readonly filename: string;
  readonly size: number;
}

async function request<T>(method: string, path: string, options: RequestOptions = {}): Promise<T> {
  return (await requestWithMeta<T>(method, path, options)).body;
}

/**
 * 与 `request` 相同，但把响应头一并带出来。
 *
 * 为什么需要它：`GET /admin/reviews` 的续页游标走响应头 `X-Next-Cursor`（响应体是冻结的
 * 裸数组，包对象属于破坏性变更）。没有响应头就拿不到下一页。
 */
async function requestWithMeta<T>(
  method: string,
  path: string,
  options: RequestOptions = {},
): Promise<{ body: T; headers: Headers }> {
  const headers = new Headers();
  headers.set('Accept', options.accept ?? 'application/json');
  if (options.body !== undefined) {
    headers.set('Content-Type', 'application/json');
  }
  if (method !== 'GET' && method !== 'HEAD') {
    const token = readCookie(CSRF_COOKIE);
    if (token) {
      headers.set('X-CSRF-Token', token);
    }
  }
  if (options.ifMatch !== undefined) {
    headers.set('If-Match', options.ifMatch);
  }

  const query = options.query && options.query.toString().length > 0 ? `?${options.query.toString()}` : '';
  const response = await fetch(`${API_BASE}${path}${query}`, {
    method,
    headers,
    credentials: 'same-origin',
    cache: 'no-store',
    redirect: 'error',
    ...(options.body === undefined ? {} : { body: JSON.stringify(options.body) }),
    ...(options.signal ? { signal: options.signal } : {}),
  });

  if (response.status === 204) {
    return { body: undefined as T, headers: response.headers };
  }
  if (!response.ok) {
    throw await toApiError(response);
  }
  const text = await response.text();
  if (text.length === 0) {
    return { body: undefined as T, headers: response.headers };
  }
  return { body: JSON.parse(text) as T, headers: response.headers };
}

/**
 * 把失败响应规约成 ApiError（含服务端的 code 与字段级 details）。
 *
 * 抽出来是因为下载端点走的是流式响应，不能用上面的 `request<T>`（它会把整包读成文本）。
 * 两端必须给出同形的错误对象，否则 UI 里"403 DOWNLOAD_DISABLED"的判定会各写一套。
 */
async function toApiError(response: Response): Promise<ApiError> {
  let code = `HTTP_${response.status}`;
  let message = response.statusText || '请求失败';
  let requestId = response.headers.get('X-Request-Id') ?? '';
  let details: components['schemas']['Error']['details'];
  const text = await response.text().catch(() => '');
  if (text.length > 0) {
    try {
      const parsed = JSON.parse(text) as Partial<components['schemas']['Error']>;
      if (typeof parsed.code === 'string') code = parsed.code;
      if (typeof parsed.message === 'string') message = parsed.message;
      if (typeof parsed.requestId === 'string') requestId = parsed.requestId;
      details = parsed.details;
    } catch {
      // 非 JSON 错误体：保留状态码信息，不回显原始文本（可能含服务端内部信息）。
    }
  }
  return new ApiError(response.status, code, message, requestId, details);
}

/** 登录前置：允许服务端在任何 GET 响应上种下 CSRF 双提交 Cookie。 */
export async function bootstrapCsrf(): Promise<void> {
  try {
    await fetch(`${API_BASE}/me`, {
      method: 'GET',
      headers: { Accept: 'application/json' },
      credentials: 'same-origin',
      cache: 'no-store',
      redirect: 'error',
    });
  } catch {
    // 网络错误留到真正的请求再报告。
  }
}

export interface SearchRequest {
  readonly q: string;
  readonly selection: FacetSelection;
  readonly cursor?: string | null;
  readonly limit?: number;
  readonly signal?: AbortSignal;
}

export const api = {
  async login(username: string, password: string): Promise<Account> {
    return request<Account>('POST', '/sessions', { body: { username, password } });
  },

  async logout(): Promise<void> {
    await request<void>('DELETE', '/sessions/current');
  },

  async me(signal?: AbortSignal): Promise<Account> {
    return request<Account>('GET', '/me', signal ? { signal } : {});
  },

  async search(input: SearchRequest): Promise<SearchPage> {
    const query = buildSearchParams({
      q: input.q,
      selection: input.selection,
      ...(input.cursor === undefined || input.cursor === null ? {} : { cursor: input.cursor }),
      ...(input.limit === undefined ? {} : { limit: input.limit }),
    });
    return request<SearchPage>('GET', '/models', {
      query,
      ...(input.signal ? { signal: input.signal } : {}),
    });
  },

  async suggest(prefix: string, types: readonly TagType[] = [], limit = 10): Promise<TagSuggestion[]> {
    const query = new URLSearchParams();
    query.set('prefix', prefix);
    for (const type of types) {
      query.append('types', type);
    }
    query.set('limit', String(limit));
    return request<TagSuggestion[]>('GET', '/tags/suggest', { query });
  },

  async getModel(id: string, signal?: AbortSignal): Promise<ModelDetail> {
    return request<ModelDetail>('GET', `/models/${encodeURIComponent(id)}`, signal ? { signal } : {});
  },

  async patchModel(id: string, patch: PatchRequest, ifMatch: string): Promise<ModelDetail> {
    return request<ModelDetail>('PATCH', `/models/${encodeURIComponent(id)}`, { body: patch, ifMatch });
  },

  /**
   * 下载该版本的源包（受控端点）。
   *
   * 走 fetch 而不是 `window.location`/裸 `<a href>`：只有拿到响应状态才能把
   * 403 `DOWNLOAD_DISABLED`（本机不提供下载）与真下载区分开——否则浏览器会把
   * 错误 JSON 当文件存下来，用户得到一个打不开的"压缩包"。
   * 代价是整包进内存后转 blob：服务端已用 PackageMaxBytes（默认 512 MiB）封顶，
   * 这里不再重复拦，但也不再像流式那样立刻落盘。
   */
  async downloadPackage(id: string): Promise<PackageDownload> {
    const response = await fetch(`${API_BASE}/models/${encodeURIComponent(id)}/package`, {
      method: 'GET',
      headers: { Accept: 'application/octet-stream' },
      credentials: 'same-origin',
      cache: 'no-store',
      redirect: 'error',
    });
    if (!response.ok) {
      throw await toApiError(response);
    }
    const blob = await response.blob();
    // 服务端名字经过 url.PathEscape；解析失败时用模型 ID 兜底（不臆造扩展名）。
    const filename = parseAttachmentFilename(response.headers.get('Content-Disposition')) ?? id;
    return { blob, filename, size: blob.size };
  },

  async bulkTag(body: BulkTagRequest): Promise<BulkTagResult> {
    return request<BulkTagResult>('POST', '/models/bulk-tag', { body });
  },

  async classifyModel(id: string, body: Partial<ClassifyRequest> = {}, signal?: AbortSignal): Promise<ClassifyResult> {
    return request<ClassifyResult>('POST', `/models/${encodeURIComponent(id)}/classify`, {
      body,
      ...(signal ? { signal } : {}),
    });
  },

  /** 已审 IR：不缓存，交给 parsePreviewIR 做浏览器端结构校验。 */
  async getPreview(modelId: string, revisionId: string, signal?: AbortSignal): Promise<PreviewIR> {
    const raw = await request<unknown>(
      'GET',
      `/models/${encodeURIComponent(modelId)}/revisions/${encodeURIComponent(revisionId)}/preview`,
      {
        accept: 'application/vnd.ysmcloset.preview-ir+json',
        ...(signal ? { signal } : {}),
      },
    );
    return parsePreviewIR(raw);
  },

  async getReviewPreview(revisionId: string, signal?: AbortSignal): Promise<PreviewIR> {
    const raw = await request<unknown>('GET', `/admin/reviews/${encodeURIComponent(revisionId)}/preview`, {
      accept: 'application/vnd.ysmcloset.preview-ir+json',
      ...(signal ? { signal } : {}),
    });
    return parsePreviewIR(raw);
  },

  resourceUrl(modelId: string, revisionId: string, resourceId: string): string {
    return `${API_BASE}/models/${encodeURIComponent(modelId)}/revisions/${encodeURIComponent(
      revisionId,
    )}/resources/${encodeURIComponent(resourceId)}`;
  },

  /** 审核预览的资源地址（路径上刻意没有模型 ID，见 httpapi 的审核路由）。 */
  reviewResourceUrl(revisionId: string, resourceId: string): string {
    return `${API_BASE}/admin/reviews/${encodeURIComponent(revisionId)}/resources/${encodeURIComponent(
      resourceId,
    )}`;
  },

  /** 按资源 ID 取二进制（同源、类型白名单由服务端保证）。 */
  async fetchResource(modelId: string, revisionId: string, resourceId: string, signal?: AbortSignal): Promise<Blob> {
    return fetchBlob(api.resourceUrl(modelId, revisionId, resourceId), signal);
  },

  /**
   * 审核通道取资源。
   *
   * 为什么不能复用 fetchResource：审核路由的路径里**没有** modelId（避免被用来枚举模型），
   * 权限判定是"管理员 + 该模型受限标签的组要求"，服务端已实现并有验收覆盖。
   */
  async fetchReviewResource(revisionId: string, resourceId: string, signal?: AbortSignal): Promise<Blob> {
    return fetchBlob(api.reviewResourceUrl(revisionId, resourceId), signal);
  },

  /**
   * 待审队列的一页 + 续页游标。
   *
   * 游标来自响应头 `X-Next-Cursor`：没有它就只能拿第一页，而队列是**最新优先**，
   * 积压超过一页时最早的待审条目会从界面上消失（看起来像"没人提交"）。
   */
  async listReviews(cursor?: string | null, limit = 20): Promise<ReviewPageResult> {
    const query = new URLSearchParams();
    if (cursor) query.set('cursor', cursor);
    query.set('limit', String(limit));
    const { body, headers } = await requestWithMeta<ReviewQueueItem[]>('GET', '/admin/reviews', { query });
    const next = headers.get('X-Next-Cursor');
    return { items: body, nextCursor: next && next.length > 0 ? next : null };
  },

  async decideReview(revisionId: string, decision: ReviewDecision, ifMatch: string): Promise<ReviewQueueItem> {
    return request<ReviewQueueItem>('PATCH', `/admin/reviews/${encodeURIComponent(revisionId)}`, {
      body: decision,
      ifMatch,
    });
  },

  async listRoots(): Promise<Root[]> {
    return request<Root[]>('GET', '/admin/roots');
  },

  /**
   * 新增根目录。
   *
   * 路径是**服务端**文件系统上的路径，这里不提供路径浏览器（规范 §7.2）：写入任何
   * 用户可控路径都会把"管理员权限"变成"任意目录读取"。
   */
  async createRoot(path: string, label: string, trusted = false): Promise<Root> {
    return request<Root>('POST', '/admin/roots', { body: { path, label, trusted } });
  },

  /**
   * 变更根目录的三个开关（可信 / 文件名同步 / 下载）。
   *
   * 至少给一个字段；每个字段各自写一条审计（`root.trust` / `root.filename_tags` /
   * `root.download_enabled`）。`filenameTags` 打开后本管理器会**重命名**该根下的文件。
   */
  async patchRoot(
    id: string,
    patch: { readonly trusted?: boolean; readonly filenameTags?: boolean; readonly downloadEnabled?: boolean },
  ): Promise<void> {
    await request<void>('PATCH', `/admin/roots/${encodeURIComponent(id)}`, { body: patch });
  },

  /**
   * 文件名 ↔ 自定义标签同步。
   *
   * `apply=false` 是预演（不改文件）；真正的改动必须显式 `apply=true`——这是唯一会
   * 修改用户原始资产的入口。
   */
  async syncFilenames(rootId: string, apply: boolean): Promise<FilenameSyncReport> {
    return request<FilenameSyncReport>('POST', `/admin/roots/${encodeURIComponent(rootId)}/filename-sync`, {
      body: { apply },
    });
  },

  async scanRoot(id: string): Promise<{ jobId: string }> {
    return request<{ jobId: string }>('POST', `/admin/roots/${encodeURIComponent(id)}/scans`);
  },

  async getJob(id: string): Promise<JobView> {
    return request<JobView>('GET', `/admin/jobs/${encodeURIComponent(id)}`);
  },

  /**
   * 账户列表的一页 + 续页游标。
   *
   * 游标来自响应头 `X-Next-Cursor`：没有它就只能显示第一页且没有"还有更多"的提示，
   * 账户较多的部署里后创建的管理员在界面上根本不存在。
   */
  async listUsers(cursor?: string | null, limit = 50): Promise<{ items: User[]; nextCursor: string | null }> {
    const query = new URLSearchParams();
    if (cursor) query.set('cursor', cursor);
    query.set('limit', String(limit));
    const { body, headers } = await requestWithMeta<User[]>('GET', '/admin/users', { query });
    const next = headers.get('X-Next-Cursor');
    return { items: body, nextCursor: next && next.length > 0 ? next : null };
  },

  async createUser(body: CreateUserRequest): Promise<User> {
    return request<User>('POST', '/admin/users', { body });
  },

  async updateUser(id: string, body: UpdateUserRequest): Promise<User> {
    return request<User>('PATCH', `/admin/users/${encodeURIComponent(id)}`, { body });
  },

  async listGroups(): Promise<Group[]> {
    return request<Group[]>('GET', '/admin/groups');
  },

  async createGroup(name: string): Promise<Group> {
    return request<Group>('POST', '/admin/groups', { body: { name } });
  },

  /** 组成员 ID（`PUT` 是整体替换，提交前必须先看得到成员）。 */
  async listGroupMembers(id: string): Promise<string[]> {
    const body = await request<{ userIds: string[] }>(
      'GET',
      `/admin/groups/${encodeURIComponent(id)}/members`,
    );
    return body.userIds;
  },

  async setGroupMembers(id: string, userIds: readonly string[]): Promise<void> {
    await request<void>('PUT', `/admin/groups/${encodeURIComponent(id)}/members`, {
      body: { userIds: [...userIds] },
    });
  },

  async listTags(type?: TagType, cursor?: string | null, limit = 100): Promise<Tag[]> {
    const query = new URLSearchParams();
    if (type) query.set('type', type);
    if (cursor) query.set('cursor', cursor);
    query.set('limit', String(limit));
    return request<Tag[]>('GET', '/admin/tags', { query });
  },

  async createTag(type: TagType, name: string): Promise<Tag> {
    return request<Tag>('POST', '/admin/tags', { body: { type, name } });
  },

  async listTagPolicies(): Promise<TagPolicy[]> {
    return request<TagPolicy[]>('GET', '/admin/tag-policies');
  },

  async getPolicyImpact(tagId: string): Promise<PolicyImpact> {
    return request<PolicyImpact>('GET', `/admin/tag-policies/${encodeURIComponent(tagId)}`);
  },

  async setTagPolicy(tagId: string, groupIds: readonly string[], ifMatch?: string): Promise<void> {
    await request<void>('PUT', `/admin/tag-policies/${encodeURIComponent(tagId)}`, {
      body: { groupIds: [...groupIds] },
      ...(ifMatch === undefined ? {} : { ifMatch }),
    });
  },

  /**
   * 审计事件的一页 + 续页游标。
   *
   * 游标来自响应头 `X-Next-Cursor`：没有它就只能看第一页，而审计是**最新在前**，
   * 超过一页之后更早的 `policy.set` / `source.rename` 再也翻不到（事后追责断链）。
   */
  async listAudit(
    filters: { action?: string; objectType?: string; objectId?: string } = {},
    cursor?: string | null,
    limit = 50,
  ): Promise<{ items: AuditEvent[]; nextCursor: string | null }> {
    const query = new URLSearchParams();
    if (filters.action) query.set('action', filters.action);
    if (filters.objectType) query.set('objectType', filters.objectType);
    if (filters.objectId) query.set('objectId', filters.objectId);
    if (cursor) query.set('cursor', cursor);
    query.set('limit', String(limit));
    const { body, headers } = await requestWithMeta<AuditEvent[]>('GET', '/admin/audit', { query });
    const next = headers.get('X-Next-Cursor');
    return { items: body, nextCursor: next && next.length > 0 ? next : null };
  },
};

/** 强 ETag 形式：`"m-<modelId>-<rowVersion>"`（与 httpapi 约定一致）。 */
export function modelETag(modelId: string, rowVersion: number): string {
  return `"m-${modelId}-${rowVersion}"`;
}

/**
 * 审核条目的 If-Match：httpapi 使用 `"r-<revisionId>-<generation>"`，
 * 版本号来自 GET /admin/reviews 响应中的 `version` 字段。
 * 冻结 OpenAPI 的 ReviewItem 未列出该字段，属于契约漂移，已记录在 web/README.md。
 */
export function reviewETag(revisionId: string, version: number): string {
  return `"r-${revisionId}-${version}"`;
}

/**
 * 标签策略的 If-Match：httpapi 使用 `"p-<tagId>-<updatedAt 微秒>"`。
 *
 * version=0 表示"我认为这条策略还不存在"——服务端会把它和"没带 If-Match"区分开，
 * 因此首次创建也受并发保护（别人先建了就会 412）。
 */
export function policyETag(tagId: string, version: number): string {
  return `"p-${tagId}-${version}"`;
}

// fetchBlob 取同源二进制（预览资源）。两条资源路由共用同一套失败语义与 Accept 头。
async function fetchBlob(url: string, signal?: AbortSignal): Promise<Blob> {
  const response = await fetch(url, {
    credentials: 'same-origin',
    cache: 'no-store',
    redirect: 'error',
    headers: { Accept: 'image/png, image/jpeg' },
    ...(signal ? { signal } : {}),
  });
  if (!response.ok) {
    throw new ApiError(response.status, `HTTP_${response.status}`, '资源不可用');
  }
  return response.blob();
}
