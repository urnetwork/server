import path from "node:path";
import { fileURLToPath } from "node:url";
import react from "@astrojs/react";
import { defineConfig } from "astro/config";
import { clientTopLevelAwaitGuard } from "./scripts/client-tla-guard.mjs";
import { publicEnvGuard } from "./scripts/check-public-env.mjs";

const here = fileURLToPath(new URL(".", import.meta.url));
const sdk = path.resolve(here, "../sdk/src");
const apiClient = path.join(sdk, "api_client.ts");
const issuer = process.env.WEB1_ISSUER;
if (!/^https:\/\/[a-z0-9.-]+\.example(:\d+)?$/.test(issuer ?? "")) throw new Error("expected a private WEB1 issuer");

// Build the stock route with the deployment's browser REST address pointed at
// the same in-process API that also serves the private issuer. This is the
// only source transformation specific to the browser fixture.
function localRestOrigin() {
  const original = 'export const DEFAULT_API_BASE_URL = "https://api.bringyour.com";';
  return {
    name: "web1-fixture-rest-origin",
    enforce: "pre",
    transform(source, id) {
      if (id !== apiClient) return;
      if (source.split(original).length !== 2) throw new Error("the SDK REST default changed");
      return source.replace(original, `export const DEFAULT_API_BASE_URL = ${JSON.stringify(issuer)};`);
    },
  };
}

export default defineConfig({
  site: issuer,
  output: "static",
  integrations: [publicEnvGuard(), clientTopLevelAwaitGuard(), react()],
  vite: {
    plugins: [localRestOrigin()],
    ssr: { noExternal: ["react-router", "react-router-dom"] },
    resolve: {
      alias: {
        "@ur": path.resolve(here, "../react/src"),
        "@urnetwork/sdk/client": path.join(sdk, "client.ts"),
        "@urnetwork/sdk": path.join(sdk, "index.ts"),
        "react-router-dom": path.resolve(here, "node_modules/react-router"),
        "react-router": path.resolve(here, "node_modules/react-router"),
      },
      dedupe: ["react", "react-dom"],
    },
    build: { target: "es2022" },
  },
  compressHTML: true,
  build: { format: "file", inlineStylesheets: "auto" },
});
