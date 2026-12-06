/**
 * 播放控制的纯逻辑：时间读数格式化与滑杆取值。
 *
 * 单独成文件是为了能单测——`scene.ts` 需要 WebGL2，jsdom 里跑不起来，
 * 于是"滑杆该显示什么、进度怎么算"这类最容易出错的算术不该埋在组件里。
 */

/** 播放位置文案：`1.20 / 2.00 s`。 */
export function formatPosition(timeSec: number, durationSec: number): string {
  const safeTime = Number.isFinite(timeSec) ? Math.max(0, timeSec) : 0;
  const safeDuration = Number.isFinite(durationSec) ? Math.max(0, durationSec) : 0;
  const clamped = safeDuration > 0 ? Math.min(safeTime, safeDuration) : 0;
  return `${clamped.toFixed(2)} / ${safeDuration.toFixed(2)} s`;
}

/**
 * 把任意输入夹到滑杆的合法区间。
 *
 * 三个真实来源会给出界值：`seek` 用 duration 夹过、播放器在 `hold` 模式下停在末帧、
 * 以及用户拖动时给出字符串。统一在这里夹一次，滑杆就不会出现 `value > max`
 * （浏览器会把滑杆画到最右端，看起来像"卡住了"）。
 */
export function clampPosition(seconds: number, durationSec: number): number {
  if (!Number.isFinite(durationSec) || durationSec <= 0) {
    return 0;
  }
  if (!Number.isFinite(seconds)) {
    return 0;
  }
  return Math.min(Math.max(0, seconds), durationSec);
}

/**
 * 播放头轮询间隔。
 *
 * 为什么不是 requestAnimationFrame：滑杆只需要"看起来在动"，10 Hz 足够；而 rAF 在
 * 后台标签页会被节流甚至停摆，rAF 驱动的进度会显得更"坏"。100 ms 的定时器在后台也会
 * 被降到 1 s 一次，但那不影响正确性（只是慢一点）。
 */
export const PLAYHEAD_POLL_MS = 100;

/**
 * 统计"本版播不了"的音频事件数量。
 *
 * 为什么要有这个数：IR 的 `mediaType` 枚举只有 `image/png` / `image/jpeg`（冻结契约），
 * 音频资源根本不会被传输，所以 `sound` 事件在浏览器里**永远**播不出来。静默忽略会让
 * 用户以为"这个模型没有音频"——把数量显示出来，才是诚实的降级。
 */
export function countAudioEvents(
  clips: ReadonlyArray<{ readonly events: ReadonlyArray<{ readonly kind: string }> }>,
): number {
  let count = 0;
  for (const clip of clips) {
    for (const event of clip.events) {
      if (event.kind === 'sound') {
        count += 1;
      }
    }
  }
  return count;
}
