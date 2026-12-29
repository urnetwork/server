// Stands in for the site's own scripts/built-pages.mjs beside its walk of the device page: the same servePages and
// answerApi over the page that stage.sh built into ../dist, since the worker has no site to build it from.
import fs from "node:fs";
import http from "node:http";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright";

const dist = fileURLToPath(new URL("../dist", import.meta.url));
const OFFLINE_CHROMIUM_ARGS = [
  "--proxy-server=direct://",
  "--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE localhost , EXCLUDE 127.0.0.1",
];
const TYPES = {
  ".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8",
  ".woff2": "font/woff2", ".svg": "image/svg+xml", ".webp": "image/webp", ".png": "image/png",
};

export async function servePages(pages) {
  for (const page of pages) fs.accessSync(path.join(dist, `${page}.html`));
  let server;
  let browser;
  const close = async () => {
    await browser?.close();
    if (server) {
      server.closeAllConnections();
      await new Promise((resolve) => server.close(resolve));
    }
  };
  try {
    server = http.createServer((request, response) => {
      const pathname = decodeURIComponent(new URL(request.url, "http://localhost").pathname);
      const wanted = path.extname(pathname) ? pathname : `${pathname === "/" ? "/index" : pathname}.html`;
      const file = path.join(dist, wanted);
      if (!file.startsWith(dist + path.sep) || !fs.existsSync(file)) {
        // with a body: Chrome puts a page of its own, at another address, in place of an empty one
        response.writeHead(404, { "Content-Type": TYPES[".html"] }).end(`<!doctype html><title>${NOT_BUILT}</title>`);
        return;
      }
      response.writeHead(200, { "Content-Type": TYPES[path.extname(file)] ?? "application/octet-stream" });
      fs.createReadStream(file).pipe(response);
    });
    await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
    browser = await chromium.launch({ executablePath: process.env.UR_WEB1_CHROMIUM_EXECUTABLE, args: OFFLINE_CHROMIUM_ARGS });
    return { dist, origin: `http://127.0.0.1:${server.address().port}`, browser, close };
  } catch (error) {
    await close();
    throw error;
  }
}

// The title of what `servePages` answers for a page that the test didn't build.
export const NOT_BUILT = "Not built for this test";

// The api on `page`: `answer(pathname, request)` gives { status, body }, or a
// promise of it, for the requests it knows, and every other request off this machine fails.
export async function answerApi(page, origin, answer) {
  const headers = { "Access-Control-Allow-Origin": "*", "Access-Control-Allow-Headers": "*", "Access-Control-Allow-Methods": "*" };
  await page.route((url) => url.origin !== origin, async (route) => {
    const request = route.request();
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers });
    const known = await answer(new URL(request.url()).pathname, request);
    if (!known) return route.abort();
    return route.fulfill({ status: known.status ?? 200, headers, contentType: "application/json", body: JSON.stringify(known.body) });
  });
}
