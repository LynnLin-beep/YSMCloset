// 浏览器真机验收入口：用真实 WebGL2 渲染一份由后端产出的 IR，并做像素级断言。
//
// 为什么放在 web/src 里由 vite 构建：要验证的是**真实产物**（Three.js 场景代码 + 打包结果），
// 不是在 node 里模拟 WebGL。scripts/verify-webgl.sh 会用仓库内的 Chrome 打开它。
//
// 判据（缺一不可）：
//   1. WebGL2 可用；
//   2. IR 能加载，几何渲染出非背景像素（模型确实画出来了）；
//   3. 播放动画并 seek 到 0.5s 后，画面与绑定姿态不同（动画真的驱动了骨骼）；
//   4. 没有任何加载警告（贴图加载成功）。
import { createViewer, detectWebGL2 } from '../viewer/scene';
import type { PreviewIR } from '../viewer/ir';

interface VerifyResult {
  ok: boolean;
  webgl2: boolean;
  renderer: string;
  warnings: string[];
  bindColored: number;
  bindChecksum: number;
  posedColored: number;
  posedChecksum: number;
  poseChanged: boolean;
  errors: string[];
  debug?: Record<string, unknown>;
  /** 绑定姿态那一帧的 PNG dataURL（由 2D canvas 导出，不依赖浏览器合成器）。 */
  snapshot?: string;
}

const out = document.getElementById('out') as HTMLPreElement;
const canvas = document.getElementById('viewer') as HTMLCanvasElement;

function report(result: VerifyResult): void {
  // 用稳定格式输出，方便 shell 侧 grep；同时挂到 window 便于将来接 CDP。
  const line = [
    `WEBGL2:${result.webgl2 ? 'ok' : 'unavailable'}`,
    `OK:${result.ok ? 'yes' : 'no'}`,
    `BIND_COLORED:${result.bindColored}`,
    `BIND_CHECKSUM:${result.bindChecksum}`,
    `POSED_COLORED:${result.posedColored}`,
    `POSED_CHECKSUM:${result.posedChecksum}`,
    `POSE_CHANGED:${result.poseChanged ? 'yes' : 'no'}`,
    `WARNINGS:${result.warnings.length}`,
    `DEBUG:${JSON.stringify(result.debug ?? {})}`,
    `ERRORS:${result.errors.join('|') || 'none'}`,
  ].join(' ');
  out.textContent = line;
  document.title = line;
  (window as unknown as { __verify?: VerifyResult }).__verify = result;
}

async function main(): Promise<void> {
  const errors: string[] = [];
  const webgl2 = detectWebGL2();
  if (!webgl2) {
    report({
      ok: false,
      webgl2,
      renderer: '',
      warnings: [],
      bindColored: 0,
      bindChecksum: 0,
      posedColored: 0,
      posedChecksum: 0,
      poseChanged: false,
      errors: ['webgl2 unavailable'],
    });
    return;
  }

  const gl = canvas.getContext('webgl2');
  const dbg = gl?.getExtension('WEBGL_debug_renderer_info');
  const renderer = dbg ? String(gl?.getParameter(dbg.UNMASKED_RENDERER_WEBGL)) : 'unknown';

  const viewer = createViewer(canvas);
  try {
    const ir = (await (await fetch('./verify/ir.json')).json()) as PreviewIR;
    const texture = await (await fetch('./verify/texture.png')).blob();
    await viewer.load(ir, async () => texture);

    const bind = viewer.captureFrame();
    paintSnapshot(bind);
    const clipId = ir.clips[0]?.id;
    if (!clipId) {
      errors.push('IR 没有动画片段');
    } else {
      viewer.playClip(clipId);
      viewer.pause();
      viewer.seek(0.5);
    }
    const posed = viewer.captureFrame();
    const warnings = [...viewer.getWarnings()];
    const ok =
      errors.length === 0 &&
      bind.colored > 0 &&
      posed.colored > 0 &&
      bind.checksum !== posed.checksum &&
      warnings.length === 0;
    if (bind.colored === 0) {
      errors.push('绑定姿态没有画出任何像素');
    }
    if (warnings.length > 0) {
      errors.push(`加载警告 ${warnings.length} 条`);
    }
    report({
      ok,
      webgl2,
      renderer,
      warnings,
      bindColored: bind.colored,
      bindChecksum: bind.checksum,
      posedColored: posed.colored,
      posedChecksum: posed.checksum,
      poseChanged: bind.checksum !== posed.checksum,
      errors,
      debug: {
        size: bind.width + "x" + bind.height,
        clientSize: canvas.clientWidth + "x" + canvas.clientHeight,
        firstPixels: Array.from(bind.pixels.slice(0, 12)),
      },
      snapshot: snapshotDataUrl(),
    });
  } catch (err) {
    errors.push(err instanceof Error ? err.message : String(err));
    report({
      ok: false,
      webgl2,
      renderer,
      warnings: [],
      bindColored: 0,
      bindChecksum: 0,
      posedColored: 0,
      posedChecksum: 0,
      poseChanged: false,
      errors,
    });
  } finally {
    viewer.dispose();
  }
}

void main();

/**
 * paintSnapshot 把 captureFrame 的像素画到 2D canvas 上。
 *
 * 目的：截图要能被人看懂。WebGL 画布默认不保留绘制缓冲，
 * 直接截屏很可能只得到清屏后的背景；把刚读回的像素重绘一次最稳。
 * WebGL 的 readPixels 原点在左下，2D canvas 在左上，所以要翻转 Y。
 */
function paintSnapshot(capture: { width: number; height: number; pixels: Uint8Array }): void {
  const snapshot = document.getElementById('snapshot') as HTMLCanvasElement | null;
  const ctx = snapshot?.getContext('2d');
  if (!snapshot || !ctx) {
    return;
  }
  const image = ctx.createImageData(capture.width, capture.height);
  for (let y = 0; y < capture.height; y++) {
    const srcRow = (capture.height - 1 - y) * capture.width * 4;
    const dstRow = y * capture.width * 4;
    image.data.set(capture.pixels.subarray(srcRow, srcRow + capture.width * 4), dstRow);
  }
  if (snapshot.width !== capture.width || snapshot.height !== capture.height) {
    snapshot.width = capture.width;
    snapshot.height = capture.height;
    snapshot.style.width = `${Math.round(capture.width / 2)}px`;
    snapshot.style.height = `${Math.round(capture.height / 2)}px`;
  }
  ctx.putImageData(image, 0, 0);
}

/** snapshotDataUrl 导出 2D 快照画布的 PNG（供脚本落盘为人工复核图）。 */
function snapshotDataUrl(): string | undefined {
  const snapshot = document.getElementById('snapshot') as HTMLCanvasElement | null;
  if (!snapshot) {
    return undefined;
  }
  try {
    return snapshot.toDataURL('image/png');
  } catch {
    return undefined;
  }
}
