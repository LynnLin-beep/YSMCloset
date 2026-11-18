/**
 * 查看器纯数学：不依赖 WebGL、DOM 或 Three.js，便于在 Node 中做 golden 测试。
 *
 * 约定（与 api/preview-ir.schema.json 一致）：
 * - 右手坐标系、Y 向上；角度为弧度，时间为秒。
 * - 16 个模型单位 = 1 个显示单位；pivot / bind pose / 顶点都在模型单位中。
 * - 骨骼局部变换 = T(modelToDisplay(pivot + bindPose.position)) * R * S；
 *   欧拉顺序固定 ZYX（先绕 X、再绕 Y、最后绕 Z，即 R = Rz * Ry * Rx）。
 * - 材质 `uvMirrored` 只翻转 U，不翻转 V。
 */

export type Vec3 = readonly [number, number, number];
export type Quat = readonly [number, number, number, number];
export type Mat4 = readonly number[];

/** 16 个模型单位 = 1 个显示单位。 */
export const MODEL_UNITS_PER_DISPLAY_UNIT = 16;

/** 旋转顺序：ZYX intrinsic == 依次应用 X、Y、Z（Bedrock 几何的常见约定）。 */
export const EULER_ORDER = 'ZYX' as const;

export const MAT4_IDENTITY: Mat4 = Object.freeze([
  1, 0, 0, 0,
  0, 1, 0, 0,
  0, 0, 1, 0,
  0, 0, 0, 1,
]);

export function modelToDisplay(v: Vec3): Vec3 {
  return [
    v[0] / MODEL_UNITS_PER_DISPLAY_UNIT,
    v[1] / MODEL_UNITS_PER_DISPLAY_UNIT,
    v[2] / MODEL_UNITS_PER_DISPLAY_UNIT,
  ];
}

export function addVec3(a: Vec3, b: Vec3): Vec3 {
  return [a[0] + b[0], a[1] + b[1], a[2] + b[2]];
}

export function multiplyQuat(a: Quat, b: Quat): Quat {
  const [ax, ay, az, aw] = a;
  const [bx, by, bz, bw] = b;
  return [
    aw * bx + ax * bw + ay * bz - az * by,
    aw * by - ax * bz + ay * bw + az * bx,
    aw * bz + ax * by - ay * bx + az * bw,
    aw * bw - ax * bx - ay * by - az * bz,
  ];
}

/** 四元数旋转（右手系，与 Three.js 的 applyQuaternion 等价）。 */
export function quatRotate(q: Quat, v: Vec3): Vec3 {
  const [qx, qy, qz, qw] = q;
  const [vx, vy, vz] = v;
  // t = 2 * (q_vec × v)
  const tx = 2 * (qy * vz - qz * vy);
  const ty = 2 * (qz * vx - qx * vz);
  const tz = 2 * (qx * vy - qy * vx);
  // v' = v + qw * t + q_vec × t
  return [
    vx + qw * tx + (qy * tz - qz * ty),
    vy + qw * ty + (qz * tx - qx * tz),
    vz + qw * tz + (qx * ty - qy * tx),
  ];
}

/**
 * 欧拉角（弧度）转四元数，顺序 ZYX：q = qz * qy * qx。
 * 这等价于把同一向量先绕 X 旋、再绕 Y 旋、最后绕 Z 旋。
 */
export function eulerZYXToQuaternion(rotation: Vec3): Quat {
  const [x, y, z] = rotation;
  const qx: Quat = [Math.sin(x / 2), 0, 0, Math.cos(x / 2)];
  const qy: Quat = [0, Math.sin(y / 2), 0, Math.cos(y / 2)];
  const qz: Quat = [0, 0, Math.sin(z / 2), Math.cos(z / 2)];
  return multiplyQuat(qz, multiplyQuat(qy, qx));
}

/** 四元数转 3x3 旋转（行主序，9 个数），供矩阵组装使用。 */
function quatToRotation3(q: Quat): number[] {
  const [x, y, z, w] = q;
  const x2 = x + x;
  const y2 = y + y;
  const z2 = z + z;
  const xx = x * x2;
  const xy = x * y2;
  const xz = x * z2;
  const yy = y * y2;
  const yz = y * z2;
  const zz = z * z2;
  const wx = w * x2;
  const wy = w * y2;
  const wz = w * z2;
  return [
    1 - (yy + zz), xy - wz, xz + wy,
    xy + wz, 1 - (xx + zz), yz - wx,
    xz - wy, yz + wx, 1 - (xx + yy),
  ];
}

export interface BindPose {
  readonly position?: Vec3;
  readonly rotation?: Vec3;
  readonly scale?: Vec3;
}

/**
 * 骨骼局部矩阵（列主序，Three.js 兼容）。
 * 平移 = (pivot + bindPose.position) / 16；旋转按 ZYX；缩放逐轴。
 */
export function composeBoneMatrix(pivot: Vec3, pose: BindPose = {}): Mat4 {
  const translation = modelToDisplay(addVec3(pivot, pose.position ?? [0, 0, 0]));
  const rotation = pose.rotation ?? [0, 0, 0];
  const scale = pose.scale ?? [1, 1, 1];
  const r = quatToRotation3(eulerZYXToQuaternion(rotation));
  const sx = scale[0];
  const sy = scale[1];
  const sz = scale[2];
  // 列主序：第 0..2 列是旋转基向量按缩放拉伸，第 3 列是平移。
  return [
    (r[0] as number) * sx, (r[3] as number) * sx, (r[6] as number) * sx, 0,
    (r[1] as number) * sy, (r[4] as number) * sy, (r[7] as number) * sy, 0,
    (r[2] as number) * sz, (r[5] as number) * sz, (r[8] as number) * sz, 0,
    translation[0], translation[1], translation[2], 1,
  ];
}

/** 列主序 4x4 矩阵乘法（a * b：先应用 b，再应用 a）。 */
export function multiplyMat4(a: Mat4, b: Mat4): Mat4 {
  const out = new Array<number>(16).fill(0);
  for (let col = 0; col < 4; col += 1) {
    for (let row = 0; row < 4; row += 1) {
      let sum = 0;
      for (let k = 0; k < 4; k += 1) {
        sum += (a[k * 4 + row] as number) * (b[col * 4 + k] as number);
      }
      out[col * 4 + row] = sum;
    }
  }
  return out;
}

/** 变换一个点（w = 1）。 */
export function transformPoint(matrix: Mat4, point: Vec3): Vec3 {
  const [x, y, z] = point;
  return [
    (matrix[0] as number) * x + (matrix[4] as number) * y + (matrix[8] as number) * z + (matrix[12] as number),
    (matrix[1] as number) * x + (matrix[5] as number) * y + (matrix[9] as number) * z + (matrix[13] as number),
    (matrix[2] as number) * x + (matrix[6] as number) * y + (matrix[10] as number) * z + (matrix[14] as number),
  ];
}

/** UV 的 U 轴镜像（模型材质声明 uvMirrored 时使用）。 */
export function mirrorU(u: number): number {
  return 1 - u;
}

/** 对一组扁平 UV（[u0,v0,u1,v1,...]）按需镜像 U，返回新数组。 */
export function applyUvMirror(uvs: readonly number[], mirrored: boolean): number[] {
  const out = new Array<number>(uvs.length);
  for (let i = 0; i < uvs.length; i += 2) {
    const u = uvs[i];
    const v = uvs[i + 1];
    if (u === undefined || v === undefined) {
      break;
    }
    out[i] = mirrored ? mirrorU(u) : u;
    out[i + 1] = v;
  }
  return out;
}

export interface Bounds {
  readonly min: Vec3;
  readonly max: Vec3;
  readonly center: Vec3;
  readonly size: Vec3;
  /** 包围球半径（包围盒对角线的一半）。 */
  readonly radius: number;
}

/** 由扁平坐标数组（[x,y,z,...]）计算轴对齐包围盒，单位与输入一致。 */
export function computeBounds(positions: readonly number[]): Bounds {
  if (positions.length < 3) {
    const zero: Vec3 = [0, 0, 0];
    return { min: zero, max: zero, center: zero, size: zero, radius: 0 };
  }
  let minX = Infinity;
  let minY = Infinity;
  let minZ = Infinity;
  let maxX = -Infinity;
  let maxY = -Infinity;
  let maxZ = -Infinity;
  for (let i = 0; i + 2 < positions.length; i += 3) {
    const x = positions[i] as number;
    const y = positions[i + 1] as number;
    const z = positions[i + 2] as number;
    if (!Number.isFinite(x) || !Number.isFinite(y) || !Number.isFinite(z)) {
      continue;
    }
    if (x < minX) minX = x;
    if (y < minY) minY = y;
    if (z < minZ) minZ = z;
    if (x > maxX) maxX = x;
    if (y > maxY) maxY = y;
    if (z > maxZ) maxZ = z;
  }
  if (!Number.isFinite(minX)) {
    const zero: Vec3 = [0, 0, 0];
    return { min: zero, max: zero, center: zero, size: zero, radius: 0 };
  }
  const size: Vec3 = [maxX - minX, maxY - minY, maxZ - minZ];
  return {
    min: [minX, minY, minZ],
    max: [maxX, maxY, maxZ],
    center: [(minX + maxX) / 2, (minY + maxY) / 2, (minZ + maxZ) / 2],
    size,
    radius: Math.hypot(size[0], size[1], size[2]) / 2,
  };
}

export interface FitViewOptions {
  readonly fovYRad: number;
  readonly aspect: number;
  readonly margin?: number;
}

export interface FitView {
  readonly target: Vec3;
  readonly distance: number;
  readonly near: number;
  readonly far: number;
}

/**
 * 自动取景：让包围球同时落在水平与垂直 FOV 内。
 * 相机位于 target 前方 distance 处；distance 随 FOV 变窄而增大。
 */
export function computeFitView(bounds: Bounds, options: FitViewOptions): FitView {
  const margin = options.margin ?? 1.15;
  const halfFovY = Math.max(options.fovYRad, 1e-3) / 2;
  const halfFovX = Math.atan(Math.tan(halfFovY) * Math.max(options.aspect, 1e-3));
  const limiting = Math.min(halfFovY, halfFovX);
  const distance = (bounds.radius / Math.sin(limiting)) * margin;
  const span = Math.max(bounds.radius * 2, 0.5);
  return {
    target: bounds.center,
    distance,
    near: Math.max(0.01, distance - span),
    far: distance + span,
  };
}

export interface Keyframe {
  readonly t: number;
  readonly v: Vec3;
  readonly curve?: 'linear' | 'step' | 'catmullrom';
}

function lerp(a: Vec3, b: Vec3, u: number): Vec3 {
  return [
    a[0] + (b[0] - a[0]) * u,
    a[1] + (b[1] - a[1]) * u,
    a[2] + (b[2] - a[2]) * u,
  ];
}

function catmullRom(p0: Vec3, p1: Vec3, p2: Vec3, p3: Vec3, u: number): Vec3 {
  const u2 = u * u;
  const u3 = u2 * u;
  const w0 = -0.5 * u3 + u2 - 0.5 * u;
  const w1 = 1.5 * u3 - 2.5 * u2 + 1;
  const w2 = -1.5 * u3 + 2 * u2 + 0.5 * u;
  const w3 = 0.5 * u3 - 0.5 * u2;
  return [
    (p0[0] * w0) + (p1[0] * w1) + (p2[0] * w2) + (p3[0] * w3),
    (p0[1] * w0) + (p1[1] * w1) + (p2[1] * w2) + (p3[1] * w3),
    (p0[2] * w0) + (p1[2] * w1) + (p2[2] * w2) + (p3[2] * w3),
  ];
}

/**
 * 按时间 t 采样关键帧。空数组返回 null；
 * 首个关键帧之前/最后一个之后按端点值 clamp；step 保持前值。
 */
export function sampleKeyframes(keys: readonly Keyframe[], t: number): Vec3 | null {
  if (keys.length === 0) {
    return null;
  }
  const sorted = [...keys].sort((a, b) => a.t - b.t);
  const first = sorted[0] as Keyframe;
  if (t <= first.t) {
    return first.v;
  }
  for (let i = 0; i < sorted.length - 1; i += 1) {
    const a = sorted[i] as Keyframe;
    const b = sorted[i + 1] as Keyframe;
    if (t > b.t) {
      continue;
    }
    const span = b.t - a.t;
    const u = span <= 0 ? 0 : (t - a.t) / span;
    if (u >= 1) {
      return b.v;
    }
    const curve = a.curve ?? 'linear';
    if (curve === 'step') {
      return a.v;
    }
    if (curve === 'catmullrom') {
      const p0 = (sorted[i - 1] ?? a).v;
      const p3 = (sorted[i + 2] ?? b).v;
      return catmullRom(p0, a.v, b.v, p3, u);
    }
    return lerp(a.v, b.v, u);
  }
  return (sorted[sorted.length - 1] as Keyframe).v;
}
