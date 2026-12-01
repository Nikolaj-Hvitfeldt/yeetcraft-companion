// Copies src/ to dist/. The UI is plain HTML, CSS, and JavaScript, so there
// is no bundler and no npm dependency to audit; Wails injects its runtime
// (window.go, window.runtime) into index.html at serve time. Files are copied
// byte for byte in sorted order, so the output is deterministic.
import { cpSync, mkdirSync, readdirSync, rmSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const root = dirname(fileURLToPath(import.meta.url));
const src = join(root, "src");
const dist = join(root, "dist");

rmSync(dist, { recursive: true, force: true });
mkdirSync(dist, { recursive: true });
for (const name of readdirSync(src).sort()) {
  cpSync(join(src, name), join(dist, name), { recursive: true });
}
console.log(`frontend: copied ${readdirSync(dist).length} entries to dist/`);
