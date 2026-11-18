/** ModelIR v1 的浏览器端类型（与 api/preview-ir.schema.json 对应，字段只读）。 */

export interface Vec3Tuple {
  readonly 0: number;
  readonly 1: number;
  readonly 2: number;
  readonly length: 3;
}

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
  readonly schema: 'ymm.preview/1';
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

const isFiniteNumber = (value: unknown): value is number =>
  typeof value === 'number' && Number.isFinite(value);

function assertVec3(value: unknown, path: string): Vec3 {
  if (!Array.isArray(value) || value.length !== 3 || !value.every(isFiniteNumber)) {
    throw new InvalidIRError(`${path} 必须是 3 个有限数值`);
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
  if (value.schema !== 'ymm.preview/1') {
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
  if (!Array.isArray(value.resources) || !Array.isArray(value.clips) || !Array.isArray(value.warnings)) {
    throw new InvalidIRError('resources/clips/warnings 必须是数组');
  }

  const skeletonIds = new Set<string>();
  for (const [index, item] of skeletons.entries()) {
    if (!isRecord(item) || typeof item.id !== 'string' || item.id.length === 0) {
      throw new InvalidIRError(`scene.skeletons[${index}].id 无效`);
    }
    if (skeletonIds.has(item.id)) {
      throw new InvalidIRError(`骨骼 ID 重复: ${item.id}`);
    }
    skeletonIds.add(item.id);
    assertVec3(item.pivot, `scene.skeletons[${index}].pivot`);
  }

  for (const [index, item] of meshes.entries()) {
    if (!isRecord(item) || typeof item.id !== 'string' || typeof item.skeletonId !== 'string') {
      throw new InvalidIRError(`scene.meshes[${index}] 缺少 id/skeletonId`);
    }
    if (!skeletonIds.has(item.skeletonId)) {
      throw new InvalidIRError(`mesh 引用了未知骨骼: ${item.skeletonId}`);
    }
    if (
      !Array.isArray(item.positions) ||
      !Array.isArray(item.uvs) ||
      !Array.isArray(item.triangles) ||
      !item.positions.every(isFiniteNumber) ||
      !item.uvs.every(isFiniteNumber) ||
      !item.triangles.every((v) => Number.isInteger(v) && (v as number) >= 0)
    ) {
      throw new InvalidIRError(`scene.meshes[${index}] 几何数据无效`);
    }
  }

  return value as unknown as PreviewIR;
}
