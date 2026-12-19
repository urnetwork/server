// FL-10. Feed this file to Node from the paired Astro checkout in the
// isolated frontend namespace. The preview changes only the in-memory module.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import path from "node:path";
import { dev } from "astro";

const { JSDOM } = createRequire(path.resolve("../react/package.json"))("jsdom");
const source = path.resolve("../react/src/config/readerDisclosure.js");
const before = readFileSync(source, "utf8");
const held = "export const PERSONAL_READERS_VERIFIED = false;";
assert.equal(before.split(held).length, 2);
const mode = process.argv[2];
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
try {
  const page = async (slug) => {
    const response = await fetch("http://127.0.0.1:" + server.address.port + "/" + slug, {redirect: "error"});
    assert.equal(response.status, 200);
    return new JSDOM(await response.text()).window.document;
  };
  const rows = (table) => {
    const result = Array.from(table.tBodies[0].rows, row =>
      Array.from(row.cells, cell => cell.textContent.trim()));
    assert.equal(result.length, preview ? 7 : 5);
    for (const row of result) {
      assert.equal(row.length, 3);
      assert.ok(row.every(Boolean));
    }
    return result;
  };
  const bot = await page("bot");
  const security = await page("security");
  const section = security.querySelector("#where-your-words-go");
  const create = security.querySelector("#create-a-team");
  assert.ok(section && create && (section.compareDocumentPosition(create) & 4));
  const expected = ["On your device", "In a TEE", "Direct", "Web search", "URnetwork"];
  if (preview) expected.splice(3, 0, "Your own plans", "Your own harnesses");
  const botRows = rows(bot.querySelector("[data-bot-words]"));
  const securityRows = rows(security.querySelector("[data-words] [lang=en] table"));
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
  assert.equal(security.querySelectorAll("[data-words] table").length, languages.length);
  for (const lang of languages) {
    const localized = rows(security.querySelector("[data-words] [lang=" + lang + "] table"));
    if (preview) {
      assert.match(localized[3][2], /OpenAI/);
      assert.match(localized[4][2], /GitHub/);
    }
  }
  console.log("FL-10", mode, "bot=1 security=6 rows=" + expected.length);
} finally {
  await server.stop();
  assert.equal(readFileSync(source, "utf8"), before);
}
