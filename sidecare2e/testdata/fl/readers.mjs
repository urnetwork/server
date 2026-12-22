// FL-10. Feed this file to Node from the paired Astro checkout in the
// isolated frontend namespace. The preview changes only the in-memory module.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import path from "node:path";
import { dev } from "astro";
import { chromium } from "playwright";

const source = path.resolve("../react/src/config/readerDisclosure.js");
const before = readFileSync(source, "utf8");
const held = "export const PERSONAL_READERS_VERIFIED = false;";
assert.equal(before.split(held).length, 2);
const mode = process.argv[2];
const executablePath = process.argv[3];
assert.ok(path.isAbsolute(executablePath));
assert.ok(["dark", "preview"].includes(mode));
const preview = mode === "preview";
const plugin = {
  name: "recorded-personal-reader-preview",
  enforce: "pre",
  load(id) {
    if (id.split("?")[0] !== source) return null;
    assert.equal(readFileSync(source, "utf8"), before);
    return before.replace(held, held.replace("false", "true"));
  },
};
const server = await dev({
  server: {host: "127.0.0.1", port: 0},
  vite: {plugins: preview ? [plugin] : []},
});
let browser;
try {
  const origin = "http://127.0.0.1:" + server.address.port;
  browser = await chromium.launch({
    executablePath,
    chromiumSandbox: process.env.SIDECAR_CHROMIUM_NO_SANDBOX !== "1",
    headless: true,
    args: ["--disable-background-networking", "--disable-quic",
      "--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1"],
  });
  // Both tables must be present in the first response. Neither analytics
  // nor client-side navigation is needed to display them.
  const context = await browser.newContext({ javaScriptEnabled: false, serviceWorkers: "block" });
  // The server bundles the site's dependencies on the first request, which a
  // busy machine takes longer over than Playwright's 30 seconds. The test's
  // own deadline still bounds both pages.
  context.setDefaultNavigationTimeout(90_000);
  await context.route("**/*", route => {
    const request = route.request();
    const navigation = request.isNavigationRequest() && request.method() === "GET";
    return navigation && new URL(request.url()).origin === origin ? route.continue() : route.abort();
  });
  const page = async slug => {
    const opened = await context.newPage();
    const address = origin + "/" + slug;
    const response = await opened.goto(address, {waitUntil: "domcontentloaded"});
    assert.equal(response.status(), 200);
    assert.equal(opened.url(), address);
    return opened;
  };
  const rows = async (page, selector) => {
    const result = await page.locator(selector).evaluate(table =>
      Array.from(table.tBodies[0].rows, row => Array.from(row.cells, cell => cell.textContent.trim())));
    assert.equal(result.length, preview ? 7 : 5);
    for (const row of result) {
      assert.equal(row.length, 3);
      assert.ok(row.every(Boolean));
    }
    return result;
  };
  const bot = await page("bot");
  const security = await page("security");
  assert.ok(await security.evaluate(() => {
    const section = document.querySelector("#where-your-words-go");
    const create = document.querySelector("#create-a-team");
    return section && create && (section.compareDocumentPosition(create) & Node.DOCUMENT_POSITION_FOLLOWING);
  }));
  const expected = ["On your device", "In a TEE", "Direct", "Web search", "URnetwork"];
  if (preview) expected.splice(3, 0, "Your own plans", "Your own harnesses");
  const botRows = await rows(bot,"[data-bot-words]");
  const securityRows = await rows(security,"[data-words] [lang=en] table");
  for (const table of [botRows, securityRows]) {
    assert.deepEqual(table.map(row => row[0]), expected);
    for (const row of table.slice(1)) {
      assert.doesNotMatch(row.join(" "), /nothing leaves|stays on (your|the) device/i);
    }
    if (preview) {
      assert.match(table[3][2], /OpenAI.*xAI.*Google/);
      assert.match(table[4][2], /Anthropic.*OpenAI.*SpaceXSI.*Google.*GitHub/);
      for (const index of [3, 4]) assert.match(table[index][1], /TEE only blocks/);
    } else {
      assert.doesNotMatch(JSON.stringify(table), /Your own plans|Your own harnesses|TEE only blocks/);
    }
  }
  if (preview) assert.deepEqual(botRows.slice(3,5), securityRows.slice(3,5));
  const languages = ["en", "ar", "de", "es", "ru", "zh"];
  assert.equal(await security.locator("[data-words] table").count(), languages.length);
  const labels = new Set();
  for (const lang of languages) {
    const localized = await rows(security,"[data-words] [lang=" + lang + "] table");
    if (preview) {
      labels.add(localized[3][0]);
      labels.add(localized[4][0]);
      assert.match(localized[3][2], /OpenAI.*xAI.*Google/);
      assert.match(localized[4][2], /Anthropic.*OpenAI.*SpaceXSI.*Google.*GitHub/);
      for (const i of [3,4]) assert.match(localized[i][1], /TEE/);
    }
  }
  if (preview) assert.equal(labels.size, 2 * languages.length);
  console.log("FL-10", mode, "bot=1 security=6 rows=" + expected.length);
} finally {
  await browser?.close();
  await server.stop();
  assert.equal(readFileSync(source, "utf8"), before);
}
