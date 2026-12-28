/** Three.js 预览容器：能力/WebGL2 降级、视角控制、贴图变体、轮盘面板。 */

import { useEffect, useRef, useState, type ReactNode } from 'react';

import { api } from '../api/client';
import type { Clip, ResourceRef, Roulette } from './ir';
import type { MaterialView, Viewer } from './scene';
import { RoulettePanel } from './RoulettePanel';
import { PLAYHEAD_POLL_MS, clampPosition, countAudioEvents, formatPosition } from './playback';
import { ErrorBanner, Loading } from '../components/ui';

type Phase = 'loading' | 'ready' | 'unsupported' | 'error';

export interface ModelViewerProps {
  readonly modelId: string;
  readonly revisionId: string;
  /**
   * library：已发布预览（/models/{id}/revisions/{rev}/…）；
   * review：待审预览（/admin/reviews/{rev}/…，路径上没有模型 ID）。
   *
   * 两条通道都加载贴图——审核要判的正是"贴图缺失/串色/UV 错"，只给灰模等于让审核盲批。
   * 权限由服务端保证（管理员 + 该模型受限标签的组要求，越权 404）。
   */
  readonly channel?: 'library' | 'review';
}

export function ModelViewer({ modelId, revisionId, channel = 'library' }: ModelViewerProps): ReactNode {
  const canvasRef = useRef<HTMLCanvasElement | null>(null);
  const viewerRef = useRef<Viewer | null>(null);
  const [phase, setPhase] = useState<Phase>('loading');
  const [error, setError] = useState<unknown>(null);
  const [materials, setMaterials] = useState<readonly MaterialView[]>([]);
  const [resources, setResources] = useState<readonly ResourceRef[]>([]);
  const [clips, setClips] = useState<readonly Clip[]>([]);
  const [roulette, setRoulette] = useState<Roulette | null>(null);
  const [warnings, setWarnings] = useState<readonly string[]>([]);
  const [selectedClip, setSelectedClip] = useState('');
  const [speed, setSpeed] = useState(1);
  // 播放位置：滑杆读它、也显示"当前 / 总长"。没有 clip 时恒为 0。
  const [position, setPosition] = useState(0);

  useEffect(() => {
    let closed = false;
    let viewer: Viewer | null = null;
    const controller = new AbortController();
    setPhase('loading');
    setError(null);
    setMaterials([]);
    setResources([]);
    setClips([]);
    setRoulette(null);
    setWarnings([]);
    setSelectedClip('');
    setSpeed(1);
    setPosition(0);

    // Three.js 按需加载（独立 chunk），首屏检索/详情不必等待 3D 运行时。
    const boot = async (): Promise<void> => {
      const sceneModule = await import('./scene');
      if (closed) {
        return;
      }
      if (!sceneModule.detectWebGL2()) {
        setPhase('unsupported');
        return;
      }
      const canvas = canvasRef.current;
      if (!canvas) {
        setError(new Error('预览画布不可用'));
        setPhase('error');
        return;
      }
      try {
        viewer = sceneModule.createViewer(canvas);
      } catch (cause) {
        setError(cause);
        setPhase('unsupported');
        return;
      }
      viewerRef.current = viewer;
      const loadIR =
        channel === 'review'
          ? api.getReviewPreview(revisionId, controller.signal)
          : api.getPreview(modelId, revisionId, controller.signal);
      const fetcher = (resourceId: string) =>
        channel === 'review'
          ? api.fetchReviewResource(revisionId, resourceId, controller.signal)
          : api.fetchResource(modelId, revisionId, resourceId, controller.signal);

      const ir = await loadIR;
      await viewer.load(ir, fetcher);
      if (closed) {
        return;
      }
      setMaterials(viewer.listMaterials());
      setResources(ir.resources);
      setClips(ir.clips);
      setRoulette(ir.roulette ?? null);
      setWarnings(viewer.getWarnings());
      setPhase('ready');
    };

    boot().catch((cause: unknown) => {
      if (closed || controller.signal.aborted) {
        return;
      }
      setError(cause);
      setPhase('error');
    });

    return () => {
      closed = true;
      controller.abort();
      viewer?.dispose();
      viewerRef.current = null;
    };
  }, [modelId, revisionId, channel]);

  const clipIds = clips.map((clip) => clip.id);
  const audioEvents = countAudioEvents(clips);
  const activeClip = clips.find((clip) => clip.id === selectedClip);
  const clipDuration = activeClip?.durationSec ?? 0;

  // 播放头轮询：只读一个数，且值不变时 **不** setState（否则 10 Hz 的无意义重渲染
  // 会把整个面板（含材质下拉、轮盘）每秒重渲 10 次）。
  useEffect(() => {
    if (phase !== 'ready' || activeClip === undefined) {
      return;
    }
    const timer = setInterval(() => {
      const now = viewerRef.current?.currentTime();
      if (now === undefined || now.clipId === null) {
        return;
      }
      setPosition((previous) => (Math.abs(previous - now.timeSec) < 0.005 ? previous : now.timeSec));
    }, PLAYHEAD_POLL_MS);
    return () => clearInterval(timer);
  }, [phase, activeClip]);
  const imageResources = resources.filter((resource) => resource.mediaType === 'image/png' || resource.mediaType === 'image/jpeg');

  return (
    <section className="viewer" aria-label="3D 预览">
      {phase === 'loading' ? <Loading label="正在加载预览…" /> : null}
      {phase === 'unsupported' ? (
        <div className="viewer-fallback">
          <strong>当前浏览器未启用 WebGL2，已降级为静态信息。</strong>
          <p>检索、详情、标签与审计仍然可用；3D 旋转与轮盘试播不可用。</p>
        </div>
      ) : null}
      {phase === 'error' ? <ErrorBanner error={error} /> : null}
      {phase !== 'unsupported' ? (
        <canvas ref={canvasRef} className="viewer-canvas" aria-label="模型 3D 画布" />
      ) : null}

      {phase === 'ready' ? (
        <div className="viewer-controls">
          <div className="control-row">
            <button type="button" onClick={() => viewerRef.current?.resetView()}>
              重置视角
            </button>
            <button type="button" onClick={() => viewerRef.current?.zoom(0.85)}>
              放大
            </button>
            <button type="button" onClick={() => viewerRef.current?.zoom(1.15)}>
              缩小
            </button>
          </div>

          <div className="control-row">
            <label>
              动画
              <select
                value={selectedClip}
                onChange={(event) => {
                  setSelectedClip(event.target.value);
                  // 换了 clip：滑杆的最大值变了，旧位置没有意义。
                  setPosition(0);
                }}
                aria-label="选择动画"
              >
                <option value="">（未选择）</option>
                {clips.map((clip) => (
                  <option key={clip.id} value={clip.id}>
                    {clip.id} · {clip.loop} · {clip.durationSec.toFixed(2)} s
                  </option>
                ))}
              </select>
            </label>
            <button
              type="button"
              disabled={selectedClip.length === 0}
              onClick={() => {
                if (selectedClip) {
                  viewerRef.current?.playClip(selectedClip);
                }
              }}
            >
              从头播放
            </button>
            <button type="button" onClick={() => viewerRef.current?.pause()}>
              暂停
            </button>
            <button type="button" onClick={() => viewerRef.current?.resume()}>
              继续
            </button>
            <button
              type="button"
              onClick={() => {
                viewerRef.current?.stopClip();
                setPosition(0);
              }}
            >
              停止
            </button>
            <label>
              速度
              <input
                type="range"
                min={0.1}
                max={4}
                step={0.1}
                value={speed}
                onChange={(event) => {
                  const next = Number(event.target.value);
                  setSpeed(next);
                  viewerRef.current?.setSpeed(next);
                }}
              />
            </label>
          </div>

          {/*
            逐时间跳转（规格 §6）：拖动即 seek，暂停时也能看到对应姿势——审核要判
            "某一帧的姿势对不对"时，光有播放/暂停是做不到的。读数同时是"停在末帧"的
            可观测证据（`hold` 模式到点后 time ≈ duration）。
          */}
          <div className="control-row">
            <label className="grow">
              播放位置
              <input
                type="range"
                min={0}
                max={Math.max(clipDuration, 0.01)}
                step={0.02}
                value={clampPosition(position, clipDuration)}
                disabled={activeClip === undefined}
                aria-label="播放位置"
                aria-valuetext={formatPosition(position, clipDuration)}
                onChange={(event) => {
                  const next = clampPosition(Number(event.target.value), clipDuration);
                  setPosition(next);
                  viewerRef.current?.seek(next);
                }}
              />
            </label>
            <span className="muted small">{formatPosition(position, clipDuration)}</span>
          </div>

          {materials.length > 0 ? (
            <div className="control-row control-row-wrap">
              <span className="muted">贴图变体</span>
              {materials.slice(0, 24).map((material) => (
                <label key={material.id} className="variant">
                  {material.id}
                  <select
                    value={material.resourceId ?? ''}
                    onChange={(event) => {
                      const resourceId = event.target.value;
                      viewerRef.current?.setMaterialResource(material.id, resourceId);
                      setMaterials((current) =>
                        current.map((entry) =>
                          entry.id === material.id ? { ...entry, resourceId: resourceId || null } : entry,
                        ),
                      );
                    }}
                    aria-label={`贴图变体 ${material.id}`}
                  >
                    <option value="">（无贴图）</option>
                    {imageResources.slice(0, 64).map((resource) => (
                      <option key={resource.id} value={resource.id}>
                        {resource.id}
                      </option>
                    ))}
                  </select>
                </label>
              ))}
            </div>
          ) : null}

          <RoulettePanel
            roulette={roulette}
            clipIds={clipIds}
            modelKey={modelId}
            onPlay={(clipId) => {
              // 轮盘点播也要反映到"动画"下拉与播放位置滑杆：否则界面说"未选择"、
              // 滑杆还是灰的，而模型其实已经在播了。
              setSelectedClip(clipId);
              setPosition(0);
              viewerRef.current?.playClip(clipId);
            }}
          />

          {audioEvents > 0 ? (
        <p className="banner banner-info small">
          该模型的动画里声明了 {audioEvents} 个音频事件，本版**不播放**：预览 IR 只传输图片资源
          （冻结契约的 mediaType 只有 PNG/JPEG），音频不在可传输范围内。
        </p>
      ) : null}

      {warnings.length > 0 ? (
            <details className="warnings">
              <summary>预览警告（{warnings.length}）</summary>
              <ul>
                {warnings.map((warning, index) => (
                  <li key={`${warning}-${index}`}>{warning}</li>
                ))}
              </ul>
            </details>
          ) : null}
        </div>
      ) : null}
    </section>
  );
}
