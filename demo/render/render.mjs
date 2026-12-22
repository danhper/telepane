// Renders a take to video: node render.mjs take.json out.mp4 [--at SECONDS out.png]
import { chromium } from 'playwright';
import { spawn, execFileSync } from 'node:child_process';
import { mkdtempSync, readFileSync, writeFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { makePlan } from './plan.mjs';

const [takePath, out, flag, second, png] = process.argv.slice(2);
const FPS = 30, WORKERS = 5;
const take = JSON.parse(readFileSync(takePath)), plan = makePlan(take);
const total = Math.round(plan.duration * FPS);
const browser = await chromium.launch();
const scene = 'file://' + fileURLToPath(new URL('./scene.html', import.meta.url));

async function open() {
  const page = await browser.newPage({ viewport: { width: 1920, height: 1080 } });
  await page.goto(scene);
  const size = await page.evaluate(([t, p]) => init(t, p), [take, plan]);
  return { page, size };
}

if (flag === '--at') {
  const { page, size } = await open();
  console.log('terminal size', size, 'duration', plan.duration.toFixed(1));
  const shots = second.split(',').map(Number);
  for (const [i, s] of shots.entries()) {
    await page.evaluate(v => seek(v), s);
    await page.screenshot({ path: png.replace('.png', `-${i}.png`) });
  }
} else {
  // Each worker renders a slice of the video; the terminal state before it is
  // replayed by the first seek.
  const dir = mkdtempSync(join(tmpdir(), 'telepane-render-'));
  await Promise.all(Array.from({ length: WORKERS }, async (_, w) => {
    const from = Math.floor(total * w / WORKERS), to = Math.floor(total * (w + 1) / WORKERS);
    const { page } = await open();
    const ff = spawn('ffmpeg', ['-y', '-v', 'error', '-f', 'image2pipe', '-framerate', String(FPS), '-c:v', 'mjpeg', '-i', '-',
      '-c:v', 'libx264', '-crf', '16', '-preset', 'fast', '-pix_fmt', 'yuv420p', join(dir, `${w}.mp4`)], { stdio: ['pipe', 'inherit', 'inherit'] });
    for (let f = from; f < to; f++) {
      await page.evaluate(v => seek(v), f / FPS);
      const img = await page.screenshot({ type: 'jpeg', quality: 95 });
      if (!ff.stdin.write(img)) await new Promise(r => ff.stdin.once('drain', r));
    }
    ff.stdin.end();
    await new Promise((ok, bad) => ff.on('close', c => c ? bad(new Error('ffmpeg ' + c)) : ok()));
  }));
  writeFileSync(join(dir, 'list'), Array.from({ length: WORKERS }, (_, w) => `file '${w}.mp4'\n`).join(''));
  execFileSync('ffmpeg', ['-y', '-v', 'error', '-f', 'concat', '-safe', '0', '-i', join(dir, 'list'), '-c', 'copy', '-movflags', '+faststart', out]);
  rmSync(dir, { recursive: true });
  console.log(`wrote ${out}: ${plan.duration.toFixed(1)} s`);
}
await browser.close();
