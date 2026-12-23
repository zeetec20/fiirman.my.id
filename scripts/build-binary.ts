#!/usr/bin/env bun
import { spawnSync } from "node:child_process";
import { existsSync } from "node:fs";
import {
  cp,
  mkdir,
  readdir,
  readFile,
  rm,
  stat,
  writeFile,
} from "node:fs/promises";
import path from "node:path";
import sharp from "sharp";

const ROOT = path.resolve(import.meta.dir, "..");
const DIST_CLIENT = path.join(ROOT, "dist", "client");
const GO_DIR = path.join(ROOT, "cmd", "fiirman");
const STAGED_ASSETS = path.join(GO_DIR, "assets");
const OUTPUT_BIN = path.join(ROOT, "fiirman");

const COMPRESSIBLE_EXTS = new Set([
  ".html",
  ".js",
  ".mjs",
  ".css",
  ".json",
  ".xml",
  ".txt",
  ".svg",
  ".ico",
  ".webmanifest",
]);

const SKIP_EXACT = new Set([
  "_headers",
  ".assetsignore",
  "images/readme-preview.webp",
]);

// Only fonts referenced in src/styles.css (@font-face) are needed at runtime;
// UnifrakturMaguntia is base64-inlined in CSS and Newsreader variable fonts are unused.
const USED_FONTS = new Set([
  "newsreader-latin-400-normal.woff2",
  "newsreader-latin-400-italic.woff2",
  "newsreader-latin-700-normal.woff2",
  "space-mono-latin-400-normal.woff2",
  "space-mono-latin-700-normal.woff2",
]);

const STATIC_WEBP_REENCODE_THRESHOLD = 40 * 1024;

const formatMB = (bytes: number): string =>
  `${(bytes / (1024 * 1024)).toFixed(2)} MB`;

const runOrThrow = (
  cmd: string,
  args: string[],
  cwd = ROOT,
  extraEnv?: Record<string, string>,
): void => {
  const res = spawnSync(cmd, args, {
    cwd,
    stdio: "inherit",
    env: { ...process.env, ...extraEnv },
  });
  if (res.status !== 0) {
    throw new Error(`Command failed (${res.status}): ${cmd} ${args.join(" ")}`);
  }
};

const walkFiles = async (dir: string): Promise<string[]> => {
  const entries = await readdir(dir, { withFileTypes: true });
  const files: string[] = [];
  for (const entry of entries) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      files.push(...(await walkFiles(full)));
    } else if (entry.isFile()) {
      files.push(full);
    }
  }
  return files;
};

const dirSizeBytes = async (dir: string): Promise<number> => {
  const files = await walkFiles(dir);
  let total = 0;
  for (const f of files) {
    total += (await stat(f)).size;
  }
  return total;
};

const findExecutable = (name: string, fallbacks: string[]): string | null => {
  const pathCheck = spawnSync("which", [name], { encoding: "utf-8" });
  if (pathCheck.status === 0 && pathCheck.stdout.trim()) {
    return pathCheck.stdout.trim().split("\n")[0];
  }
  for (const candidate of fallbacks) {
    if (existsSync(candidate)) {
      return candidate;
    }
  }
  return null;
};

const main = async (): Promise<void> => {
  console.log("1/4 Building SPA bundle (vite build --mode binary)...");
  runOrThrow(
    process.execPath,
    ["x", "vite", "build", "--mode", "binary"],
    ROOT,
    {
      NODE_ENV: "production",
      BINARY_BUILD: "1",
    },
  );

  const rawSize = await dirSizeBytes(DIST_CLIENT);
  console.log(`    Raw dist/client size: ${formatMB(rawSize)}`);

  console.log("2/4 Staging and pruning unused assets...");
  await rm(STAGED_ASSETS, { recursive: true, force: true });
  await mkdir(STAGED_ASSETS, { recursive: true });
  await cp(DIST_CLIENT, STAGED_ASSETS, { recursive: true });

  // Ensure index.html exists for Go SPA fallback when TanStack Start writes _shell.html
  const indexHtmlPath = path.join(STAGED_ASSETS, "index.html");
  const shellHtmlPath = path.join(STAGED_ASSETS, "_shell.html");
  if (!existsSync(indexHtmlPath) && existsSync(shellHtmlPath)) {
    await cp(shellHtmlPath, indexHtmlPath);
    await rm(shellHtmlPath, { force: true });
  }

  for (const rel of SKIP_EXACT) {
    await rm(path.join(STAGED_ASSETS, rel), { force: true });
  }
  await rm(path.join(STAGED_ASSETS, "og-covers"), {
    recursive: true,
    force: true,
  });

  // Prune unused font files (variable Newsreader & standalone UnifrakturMaguntia)
  const fontsDir = path.join(STAGED_ASSETS, "fonts");
  if (existsSync(fontsDir)) {
    for (const file of await walkFiles(fontsDir)) {
      if (!USED_FONTS.has(path.basename(file))) {
        await rm(file, { force: true });
      }
    }
  }

  // Remove unused source PNGs in theme/ (only *-64w.webp & *-128w.webp are used)
  const themeDir = path.join(STAGED_ASSETS, "theme");
  if (existsSync(themeDir)) {
    for (const file of await walkFiles(themeDir)) {
      if (file.toLowerCase().endsWith(".png")) {
        await rm(file, { force: true });
      }
    }
  }

  // Remove redundant .jpg/.jpeg/.png files in article/ when a .webp sibling exists
  const articleDir = path.join(STAGED_ASSETS, "article");
  if (existsSync(articleDir)) {
    for (const file of await walkFiles(articleDir)) {
      const ext = path.extname(file).toLowerCase();
      if (ext === ".jpg" || ext === ".jpeg" || ext === ".png") {
        const webpSibling = `${file.slice(0, -ext.length)}.webp`;
        if (existsSync(webpSibling)) {
          await rm(file, { force: true });
        }
      }
    }
  }

  console.log("3/4 Compressing media & pre-gzipping text assets...");
  const ffmpeg = findExecutable("ffmpeg", [
    "/opt/homebrew/bin/ffmpeg",
    "/usr/local/bin/ffmpeg",
  ]);
  const gif2webp = findExecutable("gif2webp", [
    "/opt/homebrew/bin/gif2webp",
    "/usr/local/bin/gif2webp",
  ]);

  for (const file of await walkFiles(STAGED_ASSETS)) {
    const ext = path.extname(file).toLowerCase();
    const rel = path.relative(STAGED_ASSETS, file);

    if (ext === ".gif") {
      const webpOut = `${file.slice(0, -ext.length)}.webp`;
      const before = (await stat(file)).size;

      if (ffmpeg) {
        const res = spawnSync(
          ffmpeg,
          [
            "-y",
            "-v",
            "error",
            "-i",
            file,
            "-vf",
            "scale='min(768,iw)':-2:flags=lanczos,fps=10",
            "-c:v",
            "libwebp",
            "-lossless",
            "0",
            "-compression_level",
            "6",
            "-q:v",
            "60",
            "-loop",
            "0",
            webpOut,
          ],
          { stdio: "ignore" },
        );
        if (res.status === 0 && existsSync(webpOut)) {
          const after = (await stat(webpOut)).size;
          if (after < before) {
            await rm(file, { force: true });
            continue;
          }
          await rm(webpOut, { force: true });
        }
      }

      if (gif2webp) {
        const res = spawnSync(
          gif2webp,
          ["-lossy", "-q", "70", "-m", "4", "-min_size", file, "-o", webpOut],
          { stdio: "ignore" },
        );
        if (res.status === 0 && existsSync(webpOut)) {
          const after = (await stat(webpOut)).size;
          if (after < before) {
            await rm(file, { force: true });
            continue;
          }
          await rm(webpOut, { force: true });
        }
      }
      continue;
    }

    if (
      ext === ".webp" &&
      (rel.startsWith("article/") || rel.startsWith("images/"))
    ) {
      const buf = await readFile(file);
      if (buf.length > STATIC_WEBP_REENCODE_THRESHOLD) {
        try {
          const meta = await sharp(buf).metadata();
          if (!meta.pages || meta.pages <= 1) {
            const optimized = await sharp(buf)
              .resize({ width: 960, withoutEnlargement: true })
              .webp({ quality: 78, effort: 6 })
              .toBuffer();
            if (optimized.length < buf.length) {
              await writeFile(file, optimized);
            }
          }
        } catch {
          // Keep original WebP if re-encode fails
        }
      }
      continue;
    }

    if (ext === ".png") {
      const buf = await readFile(file);
      const optimized = await sharp(buf)
        .png({
          palette: true,
          quality: 82,
          compressionLevel: 9,
          effort: 10,
        })
        .toBuffer();
      if (optimized.length < buf.length) {
        await writeFile(file, optimized);
      }
      continue;
    }

    if (COMPRESSIBLE_EXTS.has(ext)) {
      const buf = await readFile(file);
      const gz = Bun.gzipSync(buf, { level: 9 });
      if (gz.length < buf.length) {
        await writeFile(`${file}.gz`, gz);
        await rm(file, { force: true });
      }
    }
  }

  const stagedSize = await dirSizeBytes(STAGED_ASSETS);
  console.log(`    Staged embedded assets size: ${formatMB(stagedSize)}`);

  console.log("4/4 Compiling pure Go binary (./fiirman)...");
  runOrThrow(
    "go",
    ["build", "-ldflags=-s -w", "-trimpath", "-o", OUTPUT_BIN, "."],
    GO_DIR,
  );

  const binSize = (await stat(OUTPUT_BIN)).size;
  console.log(
    `Done! Built ./fiirman (${formatMB(binSize)}) from ${formatMB(rawSize)} raw assets.`,
  );
};

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
