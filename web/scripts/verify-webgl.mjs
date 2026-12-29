#!/usr/bin/env node
// 用仓库内的 chrome-headless-shell + puppeteer-core 做浏览器真机验收。
//
// 为什么用 puppeteer-core 而不是 `chrome --dump-dom`：页面里的 WebGL 渲染与贴图加载都是
// 异步的，dump-dom 会在 Promise 完成前就把 DOM 打出来（实测拿到 "pending"）。
// puppeteer-core 能等待 window.__verify 就绪，并且不下载浏览器（复用 scripts/install-chrome.sh 装好的）。
//
// 用法：node web/scripts/verify-webgl.mjs <url> <screenshot-path>
// 环境变量：YSMCLOSET_CHROME_BIN（必需）
import { writeFile } from 'node:fs/promises';
import puppeteer from 'puppeteer-core';

const [url, shotPath] = process.argv.slice(2);
if (!url) {
  console.error('用法: verify-webgl.mjs <url> [screenshot-path]');
  process.exit(2);
}
const executablePath = process.env.YSMCLOSET_CHROME_BIN;
if (!executablePath) {
  console.error('缺少 YSMCLOSET_CHROME_BIN（先 . scripts/chrome-env.sh）');
  process.exit(2);
}

const browser = await puppeteer.launch({
  executablePath,
  headless: true,
  args: [
    '--no-sandbox',
    '--disable-dev-shm-usage',
    '--enable-unsafe-swiftshader',
    '--use-angle=swiftshader',
    '--hide-scrollbars',
  ],
  defaultViewport: { width: 520, height: 420 },
  protocolTimeout: 60000,
});

let exitCode = 0;
try {
  const page = await browser.newPage();
  const consoleErrors = [];
  page.on('pageerror', (err) => consoleErrors.push(String(err)));
  page.on('console', (msg) => {
    if (msg.type() === 'error') consoleErrors.push(msg.text());
  });

  await page.goto(url, { waitUntil: 'load', timeout: 30000 });
  await page.waitForFunction('window.__verify !== undefined', { timeout: 30000 });
  const result = await page.evaluate(() => window.__verify);

  const line = [
    `WEBGL2:${result.webgl2 ? 'ok' : 'unavailable'}`,
    `OK:${result.ok ? 'yes' : 'no'}`,
    `RENDERER:${result.renderer}`,
    `BIND_COLORED:${result.bindColored}`,
    `BIND_CHECKSUM:${result.bindChecksum}`,
    `POSED_COLORED:${result.posedColored}`,
    `POSED_CHECKSUM:${result.posedChecksum}`,
    `POSE_CHANGED:${result.poseChanged ? 'yes' : 'no'}`,
    `WARNINGS:${result.warnings.length}`,
    `DEBUG:${JSON.stringify(result.debug ?? {})}`,
    `ERRORS:${result.errors.join(',') || 'none'}`,
  ].join(' ');
  console.log(line);
  if (consoleErrors.length > 0) {
    console.log(`PAGE_ERRORS:${consoleErrors.join(' | ')}`);
  }

  if (shotPath) {
    // 优先用页面导出的 2D 快照：headless 截图对 WebGL 画布并不可靠（实测拍到白底）。
    if (result.snapshot) {
      const base64 = String(result.snapshot).replace(/^data:image\/png;base64,/, '');
      await writeFile(shotPath, Buffer.from(base64, 'base64'));
    } else {
      await page.screenshot({ path: shotPath });
    }
  }

  if (!result.ok || consoleErrors.length > 0) {
    exitCode = 1;
  }
} catch (err) {
  console.error('浏览器验收异常:', err instanceof Error ? err.message : String(err));
  exitCode = 1;
} finally {
  await browser.close();
}
process.exit(exitCode);
