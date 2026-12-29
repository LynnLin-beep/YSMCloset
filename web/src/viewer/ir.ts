/** ModelIR v1 的浏览器端类型（与 api/preview-ir.schema.json 对应，字段只读）。 */

export type Vec3 = readonly [number, number, number];

export interface ResourceRef {
  readonly id: string;
  readonly mediaType: 'image/png' | 'image/jpeg';
  readonly size: number;
}

export interface Skeleton {
  readonly id: string;
  readonly parentId?: string | null;
  readonly pivot: Vec3;
  readonly bindPose?: {
    readonly position?: Vec3;
    readonly rotation?: Vec3;
    readonly scale?: Vec3;
  };
}

export interface Mesh {
  readonly id: string;
  readonly skeletonId: string;
  readonly materialId?: string | null;
  readonly positions: readonly number[];
  readonly uvs: readonly number[];
  readonly triangles: readonly number[];
}

export interface Material {
  readonly id: string;
  readonly resourceId?: string | null;
  readonly alphaMode: 'opaque' | 'cutout' | 'blend';
  readonly doubleSided?: boolean;
  readonly uvMirrored?: boolean;
}

export interface KeyframeIR {
  readonly t: number;
  readonly v: Vec3;
  readonly curve?: 'linear' | 'step' | 'catmullrom';
}

export interface BoneTrack {
  readonly boneId: string;
  readonly position: readonly KeyframeIR[];
  readonly rotation: readonly KeyframeIR[];
  readonly scale: readonly KeyframeIR[];
}

export interface PreviewEvent {
  readonly atSec: number;
  readonly kind: 'sound' | 'particle' | 'unsupported';
  readonly resourceId?: string | null;
  readonly reasonCode?: string;
}

export interface Clip {
  readonly id: string;
  readonly durationSec: number;
  readonly loop: 'once' | 'loop' | 'hold';
  readonly tracks: readonly BoneTrack[];
  readonly events: readonly PreviewEvent[];
}

export type WheelAction =
  | { readonly kind: 'play'; readonly clipId: string }
  | { readonly kind: 'submenu'; readonly menuId: string }
  | { readonly kind: 'back' }
  | {
      readonly kind: 'setting';
      readonly settingId: string;
      readonly valueType?: 'bool' | 'number';
      readonly min?: number;
      readonly max?: number;
    }
  | { readonly kind: 'unsupported'; readonly reasonCode: string };

export interface MenuItem {
  readonly label: string;
  readonly slot?: number;
  readonly action: WheelAction;
}

export interface Menu {
  readonly id: string;
  readonly label?: string;
  readonly items: readonly MenuItem[];
}

export interface Roulette {
  readonly rootId: string;
  readonly menus: readonly Menu[];
}

export interface Warning {
  readonly code: string;
  readonly scopeId?: string;
  readonly message?: string;
}

export interface Scene {
  readonly skeletons: readonly Skeleton[];
  readonly meshes: readonly Mesh[];
  readonly materials: readonly Material[];
}

export interface PreviewIR {
  readonly schema: 'ysmcloset.preview/1';
  readonly modelId: string;
  readonly revisionId: string;
  readonly scene: Scene;
  readonly resources: readonly ResourceRef[];
  readonly clips: readonly Clip[];
  readonly roulette?: Roulette | null;
  readonly warnings: readonly Warning[];
}

export class InvalidIRError extends Error {
  constructor(message: string) {
    super(message);
    this.name = 'InvalidIRError';
  }
}

const isRecord = (value: unknown): value is Record<string, unknown> =>
  typeof value === 'object' && value !== null && !Array.isArray(value);

/**
 * IR 数值的上限，与服务端 `internal/preview/validator.go` 的 `maxAbsNumber` 同一个数。
 *
 * 为什么客户端也要卡：有限但巨大的数（1e300）能通过 `Number.isFinite`，进到 GPU 之后
 * 只能得到退化矩阵（整个模型塌成一点或干脆不可见），用户看到的是"预览是空的"而没有任何
 * 提示。服务端不会产出这种值；这一条只为"不信任服务端"的自建场景兜底。
 */
const MAX_ABS_NUMBER = 1e6;

const isFiniteNumber = (value: unknown): value is number =>
  typeof value === 'number' && Number.isFinite(value);

/** 渲染前必须通过的数：有限且在 IR 范围内（见 MAX_ABS_NUMBER）。 */
const isRenderableNumber = (value: unknown): value is number =>
  isFiniteNumber(value) && Math.abs(value) <= MAX_ABS_NUMBER;

function assertVec3(value: unknown, path: string): Vec3 {
  if (!Array.isArray(value) || value.length !== 3 || !value.every(isRenderableNumber)) {
    throw new InvalidIRError(`${path} 必须是 3 个有限数值（且绝对值 ≤ ${MAX_ABS_NUMBER}）`);
  }
  return [value[0] as number, value[1] as number, value[2] as number];
}

/**
 * 浏览器端 IR 结构校验（在渲染前运行，失败即拒绝，不做部分渲染）。
 * 服务端已做完整 JSON Schema 校验；这里只防住会破坏渲染循环的形状错误。
 */
export function parsePreviewIR(value: unknown): PreviewIR {
  if (!isRecord(value)) {
    throw new InvalidIRError('IR 必须是对象');
  }
  if (value.schema !== 'ysmcloset.preview/1') {
    throw new InvalidIRError('不支持的 IR schema');
  }
  if (typeof value.modelId !== 'string' || typeof value.revisionId !== 'string') {
    throw new InvalidIRError('缺少 modelId/revisionId');
  }
  if (!isRecord(value.scene)) {
    throw new InvalidIRError('缺少 scene');
  }
  const skeletons = value.scene.skeletons;
  const meshes = value.scene.meshes;
  const materials = value.scene.materials;
  if (!Array.isArray(skeletons) || !Array.isArray(meshes) || !Array.isArray(materials)) {
    throw new InvalidIRError('scene.skeletons/meshes/materials 必须是数组');
  }
  const resources = value.resources;
  const clips = value.clips;
  const warnings = value.warnings;
  if (!Array.isArray(resources) || !Array.isArray(clips) || !Array.isArray(warnings)) {
    throw new InvalidIRError('resources/clips/warnings 必须是数组');
  }

  // 骨骼先做两遍：第一遍收 id + pivot，第二遍才校验 parentId。
  //
  // 为什么要单独校验父子关系：渲染器按 parentId 挂节点（scene.ts 的 `parent.group.add`），
  // 而 three.js 的 `Object3D.add` 只挡"把自己加给自己"，挡不住 A→B→C→A 这种环 ——
  // 环会进到 `updateMatrixWorld` 的递归里，浏览器给的是 RangeError（栈溢出），
  // viewer 永远停在"加载中"。悬空 parentId 更隐蔽：骨骼被静默挂到根，层级悄悄错了。
  // 服务端不会产出这种 IR，但浏览器侧校验器的职责就是**不信任服务端**（自建部署、
  // 老版本、反代篡改都在威胁模型里）。
  const skeletonIds = new Set<string>();
  const parents = new Map<string, string>();
  for (const [index, item] of skeletons.entries()) {
    if (!isRecord(item) || typeof item.id !== 'string' || item.id.length === 0) {
      throw new InvalidIRError(`scene.skeletons[${index}].id 无效`);
    }
    if (skeletonIds.has(item.id)) {
      throw new InvalidIRError(`骨骼 ID 重复: ${item.id}`);
    }
    skeletonIds.add(item.id);
    assertVec3(item.pivot, `scene.skeletons[${index}].pivot`);
    if (item.parentId !== undefined && item.parentId !== null) {
      if (typeof item.parentId !== 'string' || item.parentId.length === 0) {
        throw new InvalidIRError(`scene.skeletons[${index}].parentId 无效`);
      }
      parents.set(item.id, item.parentId);
    }
  }
  for (const [id, parentId] of parents) {
    if (!skeletonIds.has(parentId)) {
      throw new InvalidIRError(`骨骼 ${id} 的 parentId 引用了未知骨骼: ${parentId}`);
    }
  }
  // 环检测：从每个节点沿 parent 往上走，步数超过骨骼总数就一定是环
  // （不需要额外内存，也不怕"深链"被误判——真模型的层级深度是个位数）。
  const limit = parents.size + 1;
  for (const start of parents.keys()) {
    let cursor: string | undefined = start;
    for (let steps = 0; steps <= limit; steps += 1) {
      cursor = cursor === undefined ? undefined : parents.get(cursor);
      if (cursor === undefined) {
        break;
      }
      if (cursor === start) {
        throw new InvalidIRError(`骨骼父子关系存在环: ${start}`);
      }
    }
  }

  // 资源白名单：首版只允许 PNG/JPEG；渲染器不会尝试任何其他类型或远程地址。
  const resourceIds = new Set<string>();
  for (const [index, item] of resources.entries()) {
    if (!isRecord(item) || typeof item.id !== 'string' || !/^[A-Za-z0-9_.:-]{1,128}$/.test(item.id)) {
      throw new InvalidIRError(`resources[${index}].id 无效`);
    }
    if (resourceIds.has(item.id)) {
      throw new InvalidIRError(`资源 ID 重复: ${item.id}`);
    }
    if (item.mediaType !== 'image/png' && item.mediaType !== 'image/jpeg') {
      throw new InvalidIRError(`resources[${index}].mediaType 不受支持`);
    }
    if (!isFiniteNumber(item.size) || item.size < 0 || item.size > 134217728) {
      throw new InvalidIRError(`resources[${index}].size 越界`);
    }
    resourceIds.add(item.id);
  }

  const materialIds = new Set<string>();
  for (const [index, item] of materials.entries()) {
    if (!isRecord(item) || typeof item.id !== 'string' || item.id.length === 0) {
      throw new InvalidIRError(`scene.materials[${index}].id 无效`);
    }
    if (materialIds.has(item.id)) {
      throw new InvalidIRError(`材质 ID 重复: ${item.id}`);
    }
    materialIds.add(item.id);
    if (item.alphaMode !== 'opaque' && item.alphaMode !== 'cutout' && item.alphaMode !== 'blend') {
      throw new InvalidIRError(`scene.materials[${index}].alphaMode 无效`);
    }
    if (item.resourceId !== undefined && item.resourceId !== null) {
      if (typeof item.resourceId !== 'string' || !resourceIds.has(item.resourceId)) {
        throw new InvalidIRError(`材质引用了未知资源: ${String(item.resourceId)}`);
      }
    }
    if (item.uvMirrored !== undefined && typeof item.uvMirrored !== 'boolean') {
      throw new InvalidIRError(`scene.materials[${index}].uvMirrored 必须是布尔值`);
    }
  }

  const meshIds = new Set<string>();
  for (const [index, item] of meshes.entries()) {
    if (!isRecord(item) || typeof item.id !== 'string' || typeof item.skeletonId !== 'string') {
      throw new InvalidIRError(`scene.meshes[${index}] 缺少 id/skeletonId`);
    }
    if (meshIds.has(item.id)) {
      throw new InvalidIRError(`网格 ID 重复: ${item.id}`);
    }
    meshIds.add(item.id);
    if (!skeletonIds.has(item.skeletonId)) {
      throw new InvalidIRError(`mesh 引用了未知骨骼: ${item.skeletonId}`);
    }
    if (item.materialId !== undefined && item.materialId !== null) {
      if (typeof item.materialId !== 'string' || !materialIds.has(item.materialId)) {
        throw new InvalidIRError(`mesh 引用了未知材质: ${String(item.materialId)}`);
      }
    }
    // 分开报，别把"数组类型""数值范围""索引非负整数"三种错误混成一句"几何数据无效"：
    // 用户拿着这句话既不知道是哪个字段，也不知道该找模型作者还是该报 bug。
    if (!Array.isArray(item.positions) || !Array.isArray(item.uvs) || !Array.isArray(item.triangles)) {
      throw new InvalidIRError(`scene.meshes[${index}] positions/uvs/triangles 必须是数组`);
    }
    if (!item.positions.every(isRenderableNumber)) {
      throw new InvalidIRError(
        `scene.meshes[${index}] 顶点坐标必须是有限数值（绝对值 ≤ ${MAX_ABS_NUMBER}）`,
      );
    }
    if (!item.uvs.every(isRenderableNumber)) {
      throw new InvalidIRError(`scene.meshes[${index}] UV 必须是有限数值（绝对值 ≤ ${MAX_ABS_NUMBER}）`);
    }
    if (!item.triangles.every((v) => Number.isInteger(v) && (v as number) >= 0)) {
      throw new InvalidIRError(`scene.meshes[${index}] 三角形索引必须是非负整数`);
    }
    if (item.positions.length % 3 !== 0) {
      throw new InvalidIRError(`scene.meshes[${index}] 顶点数据长度不是 3 的倍数`);
    }
    const vertexCount = item.positions.length / 3;
    if (item.uvs.length !== vertexCount * 2) {
      throw new InvalidIRError(`scene.meshes[${index}] UV 数量与顶点数量不匹配`);
    }
    if (item.triangles.length % 3 !== 0) {
      throw new InvalidIRError(`scene.meshes[${index}] 索引数量不是 3 的倍数`);
    }
    if (item.triangles.some((value) => (value as number) >= vertexCount)) {
      throw new InvalidIRError(`scene.meshes[${index}] 索引越界`);
    }
  }

  const clipIds = new Set<string>();
  for (const [index, item] of clips.entries()) {
    if (!isRecord(item) || typeof item.id !== 'string' || item.id.length === 0) {
      throw new InvalidIRError(`clips[${index}].id 无效`);
    }
    if (clipIds.has(item.id)) {
      throw new InvalidIRError(`动画 ID 重复: ${item.id}`);
    }
    clipIds.add(item.id);
    if (!isFiniteNumber(item.durationSec) || item.durationSec < 0 || item.durationSec > 86400) {
      throw new InvalidIRError(`clips[${index}].durationSec 越界`);
    }
    if (item.loop !== 'once' && item.loop !== 'loop' && item.loop !== 'hold') {
      throw new InvalidIRError(`clips[${index}].loop 无效`);
    }
    if (!Array.isArray(item.tracks) || !Array.isArray(item.events)) {
      throw new InvalidIRError(`clips[${index}] tracks/events 必须是数组`);
    }
    for (const [trackIndex, track] of item.tracks.entries()) {
      if (!isRecord(track) || typeof track.boneId !== 'string' || !skeletonIds.has(track.boneId)) {
        throw new InvalidIRError(`clips[${index}].tracks[${trackIndex}] 引用了未知骨骼`);
      }
      for (const field of ['position', 'rotation', 'scale'] as const) {
        const keys = track[field];
        if (!Array.isArray(keys)) {
          throw new InvalidIRError(`clips[${index}].tracks[${trackIndex}].${field} 必须是关键帧数组`);
        }
        for (const key of keys) {
          if (!isRecord(key) || !isRenderableNumber(key.t) || key.t < 0 || key.t > 86400) {
            throw new InvalidIRError(`clips[${index}].tracks[${trackIndex}].${field} 关键帧时间无效`);
          }
          assertVec3(key.v, `clips[${index}].tracks[${trackIndex}].${field} 关键帧值`);
        }
      }
    }
    for (const [eventIndex, event] of item.events.entries()) {
      if (
        !isRecord(event) ||
        !isRenderableNumber(event.atSec) ||
        (event.kind !== 'sound' && event.kind !== 'particle' && event.kind !== 'unsupported')
      ) {
        throw new InvalidIRError(`clips[${index}].events[${eventIndex}] 无效`);
      }
    }
  }

  const roulette = value.roulette;
  if (roulette !== undefined && roulette !== null) {
    if (!isRecord(roulette) || typeof roulette.rootId !== 'string' || !Array.isArray(roulette.menus)) {
      throw new InvalidIRError('roulette 结构无效');
    }
    const menuIds = new Set<string>();
    for (const [index, menu] of roulette.menus.entries()) {
      if (!isRecord(menu) || typeof menu.id !== 'string' || !Array.isArray(menu.items)) {
        throw new InvalidIRError(`轮盘菜单 ${index} 结构无效`);
      }
      if (menuIds.has(menu.id)) {
        throw new InvalidIRError(`轮盘菜单 ID 重复: ${menu.id}`);
      }
      menuIds.add(menu.id);
      for (const [itemIndex, menuItem] of menu.items.entries()) {
        if (!isRecord(menuItem) || typeof menuItem.label !== 'string' || !isRecord(menuItem.action)) {
          throw new InvalidIRError(`轮盘菜单 ${menu.id} 的第 ${itemIndex} 项无效`);
        }
        assertWheelAction(menuItem.action, `轮盘菜单 ${menu.id}.${itemIndex} 的动作`);
      }
    }
  }

  for (const [index, warning] of warnings.entries()) {
    if (!isRecord(warning) || typeof warning.code !== 'string' || warning.code.length === 0) {
      throw new InvalidIRError(`warnings[${index}] 无效`);
    }
  }

  return value as unknown as PreviewIR;
}

function assertWheelAction(action: Record<string, unknown>, path: string): void {
  switch (action.kind) {
    case 'play':
      if (typeof action.clipId !== 'string' || action.clipId.length === 0) {
        throw new InvalidIRError(`${path}：play 缺少 clipId`);
      }
      return;
    case 'submenu':
      if (typeof action.menuId !== 'string' || action.menuId.length === 0) {
        throw new InvalidIRError(`${path}：submenu 缺少 menuId`);
      }
      return;
    case 'back':
      return;
    case 'setting':
      if (typeof action.settingId !== 'string' || action.settingId.length === 0) {
        throw new InvalidIRError(`${path}：setting 缺少 settingId`);
      }
      if (
        action.valueType !== undefined &&
        action.valueType !== 'bool' &&
        action.valueType !== 'number'
      ) {
        throw new InvalidIRError(`${path}：setting.valueType 无效`);
      }
      if (action.min !== undefined && !isRenderableNumber(action.min)) {
        throw new InvalidIRError(`${path}：setting.min 无效`);
      }
      if (action.max !== undefined && !isRenderableNumber(action.max)) {
        throw new InvalidIRError(`${path}：setting.max 无效`);
      }
      return;
    case 'unsupported':
      if (typeof action.reasonCode !== 'string' || action.reasonCode.length === 0) {
        throw new InvalidIRError(`${path}：unsupported 缺少 reasonCode`);
      }
      return;
    default:
      throw new InvalidIRError(`${path}：未知的轮盘动作`);
  }
}
