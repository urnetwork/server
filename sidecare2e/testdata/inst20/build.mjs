// INST-20's site: ur.io as a release builds it, with the CLI's guides in it, which the public build leaves out until the
// CLI is released (astro.config.mjs's cli-page): a claim ledger that publishes them has the site add them itself, as
// SITE-7's does. Run by Node in an astro folder that has its packages:
//
//   node build.mjs <the folder to write> <a folder of files to serve as they are, or an empty one>
//
// The test serves that folder through ur.io's own Nginx rules. src/pages may hold the Install and 404 pages alone,
// which is all it reads beside the guides and the CLI page.
import { readFileSync } from "node:fs";
import path from "node:path";
import { pathToFileURL } from "node:url";
import { build } from "astro";

const here = pathToFileURL(process.cwd() + "/");
const { CLI_GUIDES, CLI_INSTALL_GUIDE } = await import(new URL("src/config/cli-guides.js", here));
const { switches } = JSON.parse(readFileSync(new URL("src/config/cli-claim-ledger.json", here), "utf8"));
const guide = (pattern, component) => ({ pattern, entrypoint: new URL("src/components/" + component, here) });
await build({
  outDir: path.resolve(process.argv[2]),
  publicDir: path.resolve(process.argv[3]),
  integrations: switches.guidesPublished ? [] : [{
    name: "private-cli-guides",
    hooks: {
      "astro:config:setup": ({ injectRoute }) => {
        injectRoute(guide(CLI_INSTALL_GUIDE, "CliInstallGuide.astro"));
        for (const topic of Object.values(CLI_GUIDES)) injectRoute(guide(topic.path, "CliTopicGuide.astro"));
      },
    },
  }],
});
