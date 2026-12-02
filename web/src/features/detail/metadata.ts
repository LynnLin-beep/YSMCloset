/**
 * 元数据编辑（显示名 + 普通标签）的纯逻辑。
 *
 * 为什么单独一层：这些规则（哪些标签是受控的、草稿有没有真的变、PATCH 该带哪些字段）
 * 是"编辑者能做什么"的唯一表述，组件只是把它渲染出来。纯函数才测得准——组件测试只能
 * 证明"按钮点了发了请求"，证明不了"没改动时不该发请求"。
 */

import type { components } from '../../api/schema';

export type Tag = components['schemas']['Tag'];
export type ModelDetail = components['schemas']['ModelDetail'];
export type PatchRequest = components['schemas']['PatchRequest'];

/**
 * 受控标签类型：**只能经审核用例修改**（规范 §4.2）。年龄分级决定谁能看什么，
 * 编辑者直接加一个评级等于绕过审核；受限标签同理由管理员在「标签策略」里配。
 *
 * 这里是产品语义，不是 ACL 镜像：服务端仍会独立判定（`patch_authz_test.go`）。
 */
export const CONTROLLED_TAG_TYPES: readonly Tag['type'][] = ['rating'];

export function isControlledTag(tag: Pick<Tag, 'type'>): boolean {
  return CONTROLLED_TAG_TYPES.includes(tag.type);
}

/** 元数据编辑权限：编辑者及以上（与服务端 `IsEditor()` 同构；隐藏输入框不是安全边界）。 */
export function canEditMetadata(role: string | undefined): boolean {
  return role === 'editor' || role === 'admin';
}

/**
 * 标签引用：只保留 PATCH 与展示需要的三个字段。
 *
 * 为什么不是完整的 Tag：联想接口（`/tags/suggest`）返回的是 `TagSuggestion`
 * （`tagId` + `count`，没有 `canonical`），而 PATCH 只需要 id。把两者统一成这个最小形状，
 * 免得为了"补全 canonic" 再发一次请求。
 */
export interface TagRef {
  readonly id: string;
  readonly name: string;
  readonly type: Tag['type'];
}

export interface MetadataDraft {
  /** 显示名草稿（保存时 trim）。 */
  readonly displayName: string;
  /** 本次要**新增**的标签（来自联想，通常是刚创建的 custom 标签）。 */
  readonly add: readonly TagRef[];
  /** 本次要**移除**的标签 ID。 */
  readonly remove: readonly string[];
}

export function emptyDraft(detail: Pick<ModelDetail, 'displayName'>): MetadataDraft {
  return { displayName: detail.displayName, add: [], remove: [] };
}

/**
 * 把草稿折算成一次 PATCH；没有任何实际变化时返回 null。
 *
 * 为什么要"没变化就不发请求"：PATCH 每成功一次都会推进 `row_version`（版本组的
 * 平局判定也看 updated_at），无意义的保存会让别的编辑者手里的 If-Match 立刻失效。
 */
export function metadataPatch(detail: ModelDetail, draft: MetadataDraft): PatchRequest | null {
  const patch: PatchRequest = {};
  const name = draft.displayName.trim();
  if (name !== detail.displayName) {
    patch.displayName = name;
  }
  if (draft.add.length > 0) {
    patch.addTags = draft.add.map((tag) => tag.id);
  }
  if (draft.remove.length > 0) {
    patch.removeTags = [...draft.remove];
  }
  return Object.keys(patch).length === 0 ? null : patch;
}

/**
 * 保存成功后把响应合并成新的详情。
 *
 * 只取 PATCH 真正会变的字段：`versions` 在契约里是可选字段，服务端不保证回传——
 * 直接用响应替换整个 detail 会把版本面板写成空（看着像版本被删了）。
 */
export function mergeMetadataResult(previous: ModelDetail, next: ModelDetail): ModelDetail {
  return {
    ...previous,
    displayName: next.displayName,
    tags: next.tags,
    rowVersion: next.rowVersion,
    updatedAt: next.updatedAt,
    state: next.state,
  };
}

/** 标签在界面上的显示文案（类型 + 名字），用于错误与确认提示。 */
export function tagLabel(tag: Tag): string {
  return `${tag.type}:${tag.name}`;
}
