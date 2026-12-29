/**
 * Three.js 场景：加载 ModelIR v1、旋转/缩放/重置、切换贴图变体、释放旧 GPU 资源。
 *
 * 安全边界：
 * - 只渲染 IR 中的几何与通过 `fetchResource(resourceId)` 取回的同源二进制；
 *   IR 不携带 URL，本模块也绝不接受任何模型声明的远程地址。
 * - 所有文本（骨骼名、警告码）都由 React 以文本节点渲染，本模块不生成 HTML。
 *
 * 资源生命周期：
 * - 每次 `load()` 先释放上一个模型（geometry / material / texture / ImageBitmap）；
 * - `dispose()` 取消 rAF、断开事件与 ResizeObserver，并销毁 renderer。
 */

import * as THREE from 'three';

import {
  applyUvMirror,
  composeBoneMatrix,
  computeFitView,
  modelToDisplay,
  sampleKeyframes,
  type Bounds,
  type Mat4,
  type Vec3,
} from './math';
import type { Clip, Material, PreviewIR } from './ir';

export function detectWebGL2(): boolean {
  if (typeof document === 'undefined') {
    return false;
  }
  try {
    const canvas = document.createElement('canvas');
    const gl = canvas.getContext('webgl2');
    if (!gl) {
      return false;
    }
    gl.getExtension('WEBGL_lose_context')?.loseContext();
    return true;
  } catch {
    return false;
  }
}

export interface ResourceFetcher {
  (resourceId: string): Promise<Blob>;
}

export interface MaterialView {
  readonly id: string;
  readonly resourceId: string | null;
  readonly alphaMode: Material['alphaMode'];
}

export interface Viewer {
  /** 加载（或替换）IR。替换时立即释放旧 GPU 资源。 */
  load(ir: PreviewIR, fetchResource?: ResourceFetcher): Promise<void>;
  dispose(): void;
  resetView(): void;
  zoom(factor: number): void;
  rotateBy(deltaX: number, deltaY: number): void;
  playClip(clipId: string): void;
  pause(): void;
  resume(): void;
  seek(seconds: number): void;
  setSpeed(speed: number): void;
  stopClip(): void;
  listMaterials(): readonly MaterialView[];
  setMaterialResource(materialId: string, resourceId: string): void;
  getWarnings(): readonly string[];
  /**
   * 当前播放位置（没有 clip 时 clipId 为 null）。
   *
   * 为什么需要它：界面上要有"逐时间跳转"的进度感——只有 seek 没有读数，用户拖动滑杆
   * 时看不到自己在哪。它也是"停在末帧"的可观测证据（timeSec ≈ durationSec）。
   */
  currentTime(): { readonly clipId: string | null; readonly timeSec: number };
  /** 同步渲染一帧并读回像素（缩略图与自动化验收共用）。 */
  captureFrame(): FrameCapture;
}

/** FrameCapture 是一帧的像素快照。 */
export interface FrameCapture {
  readonly width: number;
  readonly height: number;
  readonly pixels: Uint8Array;
  /** 与背景色差异明显的像素数量（"模型确实被画出来"的判据）。 */
  readonly colored: number;
  /** 像素简单校验和，用于比较两帧是否不同。 */
  readonly checksum: number;
}

interface Bones {
  readonly group: THREE.Group;
  readonly pivot: Vec3;
  readonly bindPosition: Vec3;
  readonly bindRotation: Vec3;
  readonly bindScale: Vec3;
}

interface BuiltMesh {
  readonly geometry: THREE.BufferGeometry;
  readonly material: THREE.MeshStandardMaterial;
}

const DEFAULT_COLOR = 0x8fa3bf;

export interface ViewerOptions {
  readonly fetchResource?: ResourceFetcher;
}

export function createViewer(canvas: HTMLCanvasElement, options: ViewerOptions = {}): Viewer {
  const renderer = new THREE.WebGLRenderer({
    canvas,
    antialias: true,
    alpha: false,
    powerPreference: 'low-power',
  });
  renderer.outputColorSpace = THREE.SRGBColorSpace;
  const pixelRatio = Math.min(typeof window === 'undefined' ? 1 : window.devicePixelRatio || 1, 2);
  renderer.setPixelRatio(pixelRatio);

  const scene = new THREE.Scene();
  scene.background = new THREE.Color(0x0d1117);

  const camera = new THREE.PerspectiveCamera(50, 1, 0.01, 2000);
  camera.position.set(0, 0, 4);

  const hemisphere = new THREE.HemisphereLight(0xffffff, 0x334155, 1.4);
  scene.add(hemisphere);
  const keyLight = new THREE.DirectionalLight(0xffffff, 2.2);
  keyLight.position.set(2, 4, 3);
  scene.add(keyLight);
  const fillLight = new THREE.DirectionalLight(0x93b4ff, 1.1);
  fillLight.position.set(-3, -2, -2);
  scene.add(fillLight);

  const root = new THREE.Group();
  root.rotation.order = 'YXZ';
  scene.add(root);

  let ir: PreviewIR | null = null;
  let resourceFetcher: ResourceFetcher | null = options.fetchResource ?? null;
  const bones = new Map<string, Bones>();
  const builtMeshes: BuiltMesh[] = [];
  const materialByIrId = new Map<string, THREE.MeshStandardMaterial>();
  const materialResource = new Map<string, string | null>();
  const textures = new Map<string, THREE.Texture>();
  const pendingTextures = new Map<string, Promise<THREE.Texture | null>>();
  const bitmaps: ImageBitmap[] = [];
  const warnings: string[] = [];
  let loadEpoch = 0;

  let yaw = 0;
  let pitch = 0;
  let distance = 4;
  let homeDistance = 4;
  let minDistance = 0.2;
  let maxDistance = 100;
  /** 取景目标（包围盒中心），相机沿 +Z 看向它。 */
  const target = new THREE.Vector3(0, 0, 0);
  const homeTarget = new THREE.Vector3(0, 0, 0);

  let clip: Clip | null = null;
  let clipTime = 0;
  let clipSpeed = 1;
  let playing = false;

  let rafId = 0;
  let lastFrameTime = 0;
  let needsRender = true;
  let disposed = false;

  const resizeObserver =
    typeof ResizeObserver === 'undefined' ? null : new ResizeObserver(() => resize());
  resizeObserver?.observe(canvas);

  function resize(): void {
    const width = Math.max(canvas.clientWidth, 1);
    const height = Math.max(canvas.clientHeight, 1);
    renderer.setSize(width, height, false);
    camera.aspect = width / height;
    camera.updateProjectionMatrix();
    schedule();
  }

  function renderFrame(): void {
    if (disposed) {
      return;
    }
    renderer.render(scene, camera);
  }

  function schedule(): void {
    if (disposed) {
      return;
    }
    needsRender = true;
    if (rafId !== 0) {
      return;
    }
    lastFrameTime = 0;
    rafId = requestAnimationFrame(loop);
  }

  function loop(time: number): void {
    rafId = 0;
    if (disposed) {
      return;
    }
    const dt = lastFrameTime === 0 ? 0 : Math.min((time - lastFrameTime) / 1000, 0.1);
    lastFrameTime = time;
    if (clip && playing) {
      advanceClip(dt);
    }
    if (needsRender || playing) {
      needsRender = false;
      renderFrame();
    }
    if (clip && playing && rafId === 0) {
      rafId = requestAnimationFrame(loop);
    }
  }

  function updateCamera(): void {
    // 相机绕取景目标做球面轨道运动；模型本身保持不动，避免偏心模型旋转时漂移。
    const cosPitch = Math.cos(pitch);
    camera.position.set(
      target.x + distance * Math.sin(yaw) * cosPitch,
      target.y + distance * Math.sin(pitch),
      target.z + distance * Math.cos(yaw) * cosPitch,
    );
    camera.up.set(0, 1, 0);
    camera.near = Math.max(0.01, distance / 500);
    camera.far = Math.max(100, distance * 10);
    camera.updateProjectionMatrix();
    camera.lookAt(target);
    schedule();
  }

  function releaseTextures(): void {
    pendingTextures.clear();
    for (const texture of textures.values()) {
      texture.dispose();
    }
    textures.clear();
    for (const bitmap of bitmaps) {
      bitmap.close();
    }
    bitmaps.length = 0;
  }

  function releaseModel(): void {
    loadEpoch += 1;
    const disposedMaterials = new Set<THREE.Material>();
    for (const built of builtMeshes) {
      built.geometry.dispose();
      if (!disposedMaterials.has(built.material)) {
        disposedMaterials.add(built.material);
        built.material.dispose();
      }
    }
    for (const mat of materialByIrId.values()) {
      if (!disposedMaterials.has(mat)) {
        disposedMaterials.add(mat);
        mat.dispose();
      }
    }
    builtMeshes.length = 0;
    materialByIrId.clear();
    materialResource.clear();
    bones.clear();
    while (root.children.length > 0) {
      const child = root.children[0];
      if (child) {
        root.remove(child);
      }
    }
    releaseTextures();
    clip = null;
    clipTime = 0;
    playing = false;
    warnings.length = 0;
  }

  function bindPoseOf(skeleton: PreviewIR['scene']['skeletons'][number]): {
    position: Vec3;
    rotation: Vec3;
    scale: Vec3;
  } {
    const pose = skeleton.bindPose ?? {};
    return {
      position: pose.position ?? [0, 0, 0],
      rotation: pose.rotation ?? [0, 0, 0],
      scale: pose.scale ?? [1, 1, 1],
    };
  }

  function applyBone(bonesMap: Map<string, Bones>, boneId: string, position?: Vec3, rotation?: Vec3, scale?: Vec3): void {
    const bone = bonesMap.get(boneId);
    if (!bone) {
      return;
    }
    const localPosition = modelToDisplay([
      bone.pivot[0] + (position ?? bone.bindPosition)[0],
      bone.pivot[1] + (position ?? bone.bindPosition)[1],
      bone.pivot[2] + (position ?? bone.bindPosition)[2],
    ]);
    bone.group.position.set(localPosition[0], localPosition[1], localPosition[2]);
    const r = rotation ?? bone.bindRotation;
    bone.group.rotation.order = 'ZYX';
    bone.group.rotation.set(r[0], r[1], r[2]);
    const s = scale ?? bone.bindScale;
    bone.group.scale.set(s[0], s[1], s[2]);
  }

  function restoreBindPose(): void {
    for (const [id, bone] of bones) {
      applyBone(bones, id, bone.bindPosition, bone.bindRotation, bone.bindScale);
    }
  }

  function advanceClip(dt: number): void {
    if (!clip) {
      return;
    }
    clipTime += dt * clipSpeed;
    if (clipTime >= clip.durationSec) {
      if (clip.loop === 'loop' && clip.durationSec > 0) {
        clipTime %= clip.durationSec;
      } else {
        clipTime = clip.durationSec;
        playing = false;
      }
    }
    applyClipPose(clipTime);
  }

  function applyClipPose(time: number): void {
    if (!clip) {
      return;
    }
    restoreBindPose();
    for (const track of clip.tracks) {
      const position = sampleKeyframes(track.position, time);
      const rotation = sampleKeyframes(track.rotation, time);
      const scale = sampleKeyframes(track.scale, time);
      applyBone(
        bones,
        track.boneId,
        position ?? undefined,
        rotation ?? undefined,
        scale ?? undefined,
      );
    }
    schedule();
  }

  async function loadTexture(resourceId: string, epoch: number): Promise<THREE.Texture | null> {
    if (disposed || epoch !== loadEpoch) {
      return null;
    }
    if (!resourceFetcher) {
      warnings.push(`资源 ${resourceId} 无加载器`);
      return null;
    }
    const cached = textures.get(resourceId);
    if (cached) {
      return cached;
    }
    // 同代次并发复用同一贴图加载：避免多材质共享贴图时重复拉取解码并覆盖泄漏旧 Texture。
    const inflight = pendingTextures.get(resourceId);
    if (inflight) {
      return inflight;
    }
    const task = (async (): Promise<THREE.Texture | null> => {
      let bitmap: ImageBitmap | null = null;
      try {
        const blob = await resourceFetcher(resourceId);
        if (disposed || epoch !== loadEpoch) {
          return null;
        }
        bitmap = await createImageBitmap(blob);
        if (disposed || epoch !== loadEpoch) {
          bitmap.close();
          return null;
        }
        const texture = new THREE.Texture(bitmap);
        texture.colorSpace = THREE.SRGBColorSpace;
        // Minecraft 贴图 UV 原点在左上角；不额外翻转。
        texture.flipY = false;
        texture.wrapS = THREE.ClampToEdgeWrapping;
        texture.wrapT = THREE.ClampToEdgeWrapping;
        texture.minFilter = THREE.LinearMipmapLinearFilter;
        texture.magFilter = THREE.LinearFilter;
        texture.needsUpdate = true;
        textures.set(resourceId, texture);
        bitmaps.push(bitmap);
        return texture;
      } catch {
        bitmap?.close();
        // 只报告逻辑资源 ID；不回显服务端内部信息，也不尝试远程 URL。
        if (!disposed && epoch === loadEpoch) {
          warnings.push(`资源 ${resourceId} 加载失败`);
        }
        return null;
      } finally {
        if (epoch === loadEpoch) {
          pendingTextures.delete(resourceId);
        }
      }
    })();
    pendingTextures.set(resourceId, task);
    return task;
  }

  async function assignTexture(materialId: string, resourceId: string, epoch = loadEpoch): Promise<void> {
    const material = materialByIrId.get(materialId);
    if (!material || disposed || epoch !== loadEpoch) {
      return;
    }
    materialResource.set(materialId, resourceId);
    const texture = await loadTexture(resourceId, epoch);
    if (!texture || disposed || epoch !== loadEpoch || materialResource.get(materialId) !== resourceId) {
      return;
    }
    material.map = texture;
    material.color.setHex(0xffffff);
    material.needsUpdate = true;
    schedule();
  }

  function buildMaterials(materials: readonly Material[]): void {
    for (const source of materials) {
      const material = new THREE.MeshStandardMaterial({
        color: source.resourceId ? DEFAULT_COLOR : 0xcbd5e1,
        roughness: 0.85,
        metalness: 0.0,
        transparent: source.alphaMode === 'blend',
        alphaTest: source.alphaMode === 'cutout' ? 0.5 : 0,
        side: source.doubleSided ? THREE.DoubleSide : THREE.FrontSide,
      });
      materialByIrId.set(source.id, material);
      materialResource.set(source.id, source.resourceId ?? null);
    }
  }

  function buildSkeletons(skeletons: PreviewIR['scene']['skeletons']): void {
    const pending = new Map<string, PreviewIR['scene']['skeletons'][number]>();
    for (const skeleton of skeletons) {
      pending.set(skeleton.id, skeleton);
      const pose = bindPoseOf(skeleton);
      const group = new THREE.Group();
      group.name = skeleton.id;
      bones.set(skeleton.id, {
        group,
        pivot: skeleton.pivot,
        bindPosition: pose.position,
        bindRotation: pose.rotation,
        bindScale: pose.scale,
      });
    }
    for (const skeleton of skeletons) {
      const bone = bones.get(skeleton.id);
      if (!bone) continue;
      const parent = skeleton.parentId ? bones.get(skeleton.parentId) : undefined;
      if (parent) {
        parent.group.add(bone.group);
      } else {
        root.add(bone.group);
      }
    }
    // 绑定姿态通过纯函数 composeBoneMatrix 锁定（golden 测试覆盖同一函数）。
    for (const [id, bone] of bones) {
      const source = pending.get(id);
      if (!source) continue;
      const matrix: Mat4 = composeBoneMatrix(source.pivot, {
        position: bone.bindPosition,
        rotation: bone.bindRotation,
        scale: bone.bindScale,
      });
      const local = new THREE.Matrix4().fromArray([...matrix]);
      local.decompose(bone.group.position, bone.group.quaternion, bone.group.scale);
      bone.group.rotation.order = 'ZYX';
    }
  }

  function buildMeshes(meshes: PreviewIR['scene']['meshes']): void {
    const uvMirroredById = new Map<string, boolean>();
    for (const item of ir?.scene.materials ?? []) {
      uvMirroredById.set(item.id, item.uvMirrored ?? false);
    }
    for (const source of meshes) {
      const materialId = source.materialId ?? null;
      const material =
        (materialId ? materialByIrId.get(materialId) : undefined) ??
        new THREE.MeshStandardMaterial({ color: 0xcbd5e1, roughness: 0.85 });
      const geometry = new THREE.BufferGeometry();
      const positions = new Float32Array(source.positions.length);
      for (let i = 0; i < source.positions.length; i += 1) {
        positions[i] = (source.positions[i] as number) / 16;
      }
      geometry.setAttribute('position', new THREE.BufferAttribute(positions, 3));
      const uvMirrored = materialId ? (uvMirroredById.get(materialId) ?? false) : false;
      const uvs = applyUvMirror(source.uvs, uvMirrored);
      geometry.setAttribute('uv', new THREE.BufferAttribute(new Float32Array(uvs), 2));
      geometry.setIndex([...source.triangles]);
      geometry.computeVertexNormals();
      geometry.computeBoundingBox();
      geometry.computeBoundingSphere();
      const mesh = new THREE.Mesh(geometry, material);
      mesh.frustumCulled = true;
      const bone = bones.get(source.skeletonId);
      if (bone) {
        bone.group.add(mesh);
      } else {
        root.add(mesh);
      }
      builtMeshes.push({ geometry, material });
    }
  }

  function frameAll(): void {
    root.updateMatrixWorld(true);
    const box = new THREE.Box3().setFromObject(root);
    if (box.isEmpty()) {
      homeTarget.set(0, 0, 0);
      target.set(0, 0, 0);
      homeDistance = 4;
      distance = 4;
      updateCamera();
      return;
    }
    const size = new THREE.Vector3();
    box.getSize(size);
    const center = new THREE.Vector3();
    box.getCenter(center);
    const bounds: Bounds = {
      min: [box.min.x, box.min.y, box.min.z],
      max: [box.max.x, box.max.y, box.max.z],
      center: [center.x, center.y, center.z],
      size: [size.x, size.y, size.z],
      radius: size.length() / 2,
    };
    const view = computeFitView(bounds, {
      fovYRad: (camera.fov * Math.PI) / 180,
      aspect: camera.aspect,
      margin: 1.2,
    });
    homeDistance = Math.max(view.distance, 0.5);
    minDistance = Math.max(homeDistance * 0.15, 0.05);
    maxDistance = Math.max(homeDistance * 8, 10);
    distance = homeDistance;
    homeTarget.copy(center);
    target.copy(center);
    updateCamera();
  }

  async function load(next: PreviewIR, fetchResource?: ResourceFetcher): Promise<void> {
    if (disposed) {
      return;
    }
    releaseModel();
    ir = next;
    resourceFetcher = fetchResource ?? options.fetchResource ?? null;
    resize();
    buildMaterials(next.scene.materials);
    buildSkeletons(next.scene.skeletons);
    buildMeshes(next.scene.meshes);
    root.rotation.set(0, 0, 0);
    yaw = 0;
    pitch = 0;
    frameAll();

    // 纹理并行加载；失败只记录警告，几何仍可渲染（不把局部错误伪装成成功）。
    const epoch = loadEpoch;
    const tasks: Promise<void>[] = [];
    for (const material of next.scene.materials) {
      if (material.resourceId) {
        tasks.push(assignTexture(material.id, material.resourceId, epoch));
      }
    }
    await Promise.all(tasks);
    if (!disposed && epoch === loadEpoch) {
      schedule();
    }
  }

  interface PointerState {
    active: boolean;
    x: number;
    y: number;
    pointerId: number;
  }

  const pointerState: PointerState = {
    active: false,
    x: 0,
    y: 0,
    pointerId: -1,
  };

  function onPointerDown(event: PointerEvent): void {
    pointerState.active = true;
    pointerState.x = event.clientX;
    pointerState.y = event.clientY;
    pointerState.pointerId = event.pointerId;
    canvas.setPointerCapture?.(event.pointerId);
  }

  function onPointerMove(event: PointerEvent): void {
    if (!pointerState.active || event.pointerId !== pointerState.pointerId) {
      return;
    }
    const dx = event.clientX - pointerState.x;
    const dy = event.clientY - pointerState.y;
    pointerState.x = event.clientX;
    pointerState.y = event.clientY;
    api.rotateBy(dx, dy);
  }

  function onPointerUp(event: PointerEvent): void {
    if (event.pointerId !== pointerState.pointerId) {
      return;
    }
    pointerState.active = false;
    try {
      if (canvas.hasPointerCapture?.(event.pointerId)) {
        canvas.releasePointerCapture?.(event.pointerId);
      }
    } catch {
      // pointercancel 或指针已释放时忽略浏览器抛出的 NotFoundError。
    }
  }

  function onWheel(event: WheelEvent): void {
    event.preventDefault();
    api.zoom(event.deltaY > 0 ? 1.1 : 0.9);
  }

  function onContextLost(event: Event): void {
    event.preventDefault();
    if (rafId !== 0) {
      cancelAnimationFrame(rafId);
      rafId = 0;
    }
    warnings.push('WebGL 上下文丢失，正在等待恢复');
  }

  function onContextRestored(): void {
    if (!disposed) {
      for (const texture of textures.values()) {
        texture.needsUpdate = true;
      }
      schedule();
    }
  }

  canvas.addEventListener('pointerdown', onPointerDown);
  canvas.addEventListener('pointermove', onPointerMove);
  canvas.addEventListener('pointerup', onPointerUp);
  canvas.addEventListener('pointercancel', onPointerUp);
  canvas.addEventListener('wheel', onWheel, { passive: false });
  canvas.addEventListener('webglcontextlost', onContextLost);
  canvas.addEventListener('webglcontextrestored', onContextRestored);

  const api: Viewer = {
    load,
    dispose(): void {
      if (disposed) {
        return;
      }
      disposed = true;
      if (rafId !== 0) {
        cancelAnimationFrame(rafId);
        rafId = 0;
      }
      resizeObserver?.disconnect();
      canvas.removeEventListener('pointerdown', onPointerDown);
      canvas.removeEventListener('pointermove', onPointerMove);
      canvas.removeEventListener('pointerup', onPointerUp);
      canvas.removeEventListener('pointercancel', onPointerUp);
      canvas.removeEventListener('wheel', onWheel);
      canvas.removeEventListener('webglcontextlost', onContextLost);
      canvas.removeEventListener('webglcontextrestored', onContextRestored);
      releaseModel();
      ir = null;
      renderer.dispose();
      renderer.forceContextLoss();
    },
    resetView(): void {
      yaw = 0;
      pitch = 0;
      distance = homeDistance;
      target.copy(homeTarget);
      root.rotation.set(0, 0, 0);
      updateCamera();
    },
    zoom(factor: number): void {
      distance = Math.min(maxDistance, Math.max(minDistance, distance * factor));
      updateCamera();
    },
    rotateBy(deltaX: number, deltaY: number): void {
      yaw -= deltaX * 0.01;
      pitch = Math.min(1.45, Math.max(-1.45, pitch - deltaY * 0.01));
      updateCamera();
    },
    playClip(clipId: string): void {
      const next = ir?.clips.find((item) => item.id === clipId);
      if (!next) {
        warnings.push(`动画 ${clipId} 不存在`);
        return;
      }
      clip = next;
      clipTime = 0;
      clipSpeed = 1;
      playing = true;
      applyClipPose(0);
      schedule();
    },
    pause(): void {
      playing = false;
      schedule();
    },
    resume(): void {
      if (clip) {
        playing = true;
        schedule();
      }
    },
    seek(seconds: number): void {
      if (!clip) return;
      clipTime = Math.min(clip.durationSec, Math.max(0, seconds));
      applyClipPose(clipTime);
    },
    currentTime(): { clipId: string | null; timeSec: number } {
      return clip ? { clipId: clip.id, timeSec: clipTime } : { clipId: null, timeSec: 0 };
    },
    setSpeed(speed: number): void {
      clipSpeed = Math.min(4, Math.max(0.1, speed));
    },
    stopClip(): void {
      clip = null;
      clipTime = 0;
      playing = false;
      restoreBindPose();
      schedule();
    },
    listMaterials(): readonly MaterialView[] {
      return ir
        ? ir.scene.materials.map((material) => ({
            id: material.id,
            resourceId: materialResource.get(material.id) ?? null,
            alphaMode: material.alphaMode,
          }))
        : [];
    },
    setMaterialResource(materialId: string, resourceId: string): void {
      void assignTexture(materialId, resourceId);
    },
  /**
   * captureFrame 同步渲染一帧并读回像素。
   *
   * 存在理由：自动验收需要"确定性的一帧"（RAF 时机不可控），
   * 而 WebGL 默认不保留绘制缓冲，事后 readPixels 会读到空帧。
   * 这里先 render 再立刻 readPixels，保证读到的是刚画的那一帧。
   * 将来的缩略图生成也会复用这条路径。
   */
  captureFrame(): FrameCapture {
    renderFrame();
    const gl = renderer.getContext();
    const width = gl.drawingBufferWidth;
    const height = gl.drawingBufferHeight;
    const pixels = new Uint8Array(width * height * 4);
    gl.readPixels(0, 0, width, height, gl.RGBA, gl.UNSIGNED_BYTE, pixels);
    // 背景色是 0x0d1117；统计"非背景"像素，作为"模型真的画出来了"的判据。
    const bg = { r: 0x0d, g: 0x11, b: 0x17 };
    let colored = 0;
    let checksum = 0;
    for (let i = 0; i < pixels.length; i += 4) {
      const dr = Math.abs(pixels[i]! - bg.r);
      const dg = Math.abs(pixels[i + 1]! - bg.g);
      const db = Math.abs(pixels[i + 2]! - bg.b);
      if (dr + dg + db > 24) {
        colored++;
      }
      checksum = (checksum * 31 + pixels[i]! + pixels[i + 1]! * 3 + pixels[i + 2]! * 7) >>> 0;
    }
    return { width, height, pixels, colored, checksum };
  },
    getWarnings(): readonly string[] {
      return [...warnings];
    },
  };

  updateCamera();
  return api;
}
