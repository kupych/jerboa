import { execSync } from "child_process";
import { readFileSync, writeFileSync } from "fs";
import { resolve } from "path";
import { defineConfig, loadEnv, type Plugin } from "vite";
import { svelte } from "@sveltejs/vite-plugin-svelte";
import tailwindcss from "@tailwindcss/vite";

const gitVersion = execSync("git describe --tags").toString().trim();

function swVersionPlugin(): Plugin {
  return {
    name: "sw-version",
    writeBundle({ dir }) {
      if (!dir) return;
      const swPath = resolve(dir, "sw.js");
      try {
        const content = readFileSync(swPath, "utf-8");
        writeFileSync(swPath, content.replace("__SW_VERSION__", gitVersion));
      } catch {}
    },
  };
}

// Proxy to wherever the backend listens: JERBOA_ADDR from the repo-root .env.
const { JERBOA_ADDR = ":8080" } = loadEnv("development", resolve(__dirname, ".."), "JERBOA_ADDR");
const backend = `localhost:${JERBOA_ADDR.split(":").pop()}`;

export default defineConfig({
  define: {
    "version": `"${gitVersion}"`,
  },
  plugins: [tailwindcss(), svelte(), swVersionPlugin()],
  server: {
    proxy: {
      "/api": `http://${backend}`,
      "/auth": `http://${backend}`,
      "/ws": {
        target: `ws://${backend}`,
        ws: true,
      },
    },
  },
});
