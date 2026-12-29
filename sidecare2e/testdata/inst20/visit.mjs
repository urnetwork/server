// INST-20's visitor: reads ur.io's install guide, follows its links to the uninstall scripts, and reads the Install and
// CLI pages, and prints what the pages showed as one line of json, which the test judges.
//
//   node visit.mjs node     <host:port of the site>                                         the pages with no browser
//   node visit.mjs headless <host:port of the site> <playwright/index.mjs> <the browser>    in a browser
//
// Stdin holds {"guide": path, "scripts": [paths], "pages": [paths], "locales": [tags]}.
import http from "node:http";
import { readFileSync } from "node:fs";

const [mode, address, playwright, executablePath] = process.argv.slice(2);
const asked = JSON.parse(readFileSync(0, "utf8"));
const [hostname, port] = address.split(":");

// What a part of a page shows: its text, its commands, a line of a code box each, and its links. The part is the guide
// from the heading with id to its end, or the element itself where whole is set.
const words = (text) => text.replace(/\s+/g, " ").trim();
const lines = (text) => text.split("\n").map(words).filter((line) => line !== "");
const named = { amp: "&", lt: "<", gt: ">", quot: '"', "#39": "'", nbsp: " " };
const plain = (html) => html.replace(/<(script|style)\b[\s\S]*?<\/\1>/g, " ").replace(/<[^>]+>/g, "")
  .replace(/&(#x[0-9a-f]+|#\d+|\w+);/gi, (all, name) => named[name] ??
    (name[0] === "#" ? String.fromCodePoint(name[1].toLowerCase() === "x" ? parseInt(name.slice(2), 16) : Number(name.slice(1))) : all));
const decoded = (html) => words(plain(html));
const shown = (html) => ({
  text: decoded(html),
  commands: Array.from(html.matchAll(/<code\b[^>]*translate="no"[^>]*>([\s\S]*?)<\/code>/g), ([, code]) => lines(plain(code))).flat(),
  links: Array.from(html.matchAll(/<a\b[^>]*href="([^"]*)"[^>]*>([\s\S]*?)<\/a>/g), ([, href, text]) => ({ href: decoded(href), text: decoded(text) })),
});

const request = (path, locale) => new Promise((resolve, reject) => {
  const sent = http.request({ hostname, port, path, headers: { Host: "ur.io", "Accept-Language": locale ?? "en" } }, (answer) => {
    const parts = [];
    answer.on("data", (part) => parts.push(part));
    answer.on("end", () => resolve({ status: answer.statusCode, headers: answer.headers, body: Buffer.concat(parts).toString("utf8") }));
    answer.on("error", reject);
  });
  sent.on("error", reject);
  sent.end();
});

const visitWithNode = async () => {
  const guide = async (locale) => {
    const { status, body } = await request(asked.guide, locale);
    const part = body.split(/<h2\b[^>]*\bid="uninstall"/)[1]?.split(/<a\b[^>]*\bclass="cta-primary"/)[0] ?? "";
    return { status, path: asked.guide, lang: body.match(/<html\b[^>]*\blang="([^"]*)"/)?.[1] ?? "", dir: body.match(/<html\b[^>]*\bdir="([^"]*)"/)?.[1] ?? "", ...shown("<h2 " + part) };
  };
  const scripts = {};
  for (const path of asked.scripts) {
    const { status, headers, body } = await request(path);
    scripts[path] = { status, type: headers["content-type"] ?? "", disposition: headers["content-disposition"] ?? "", sniff: headers["x-content-type-options"] ?? "", body, shown: body };
  }
  const pages = {};
  for (const path of asked.pages) {
    const { status, body } = await request(path);
    const box = body.split(/<section\b[^>]*\bid="install-cli"[^>]*>/)[1]?.split("</section>")[0] ?? "";
    pages[path] = { status, ...shown(body.replace(/^[\s\S]*?<body\b/, "<body")), box: shown(box) };
  }
  const locales = {};
  for (const locale of asked.locales) locales[locale] = await guide(locale);
  return { guide: await guide(), scripts, pages, locales };
};

const visitWithBrowser = async () => {
  const { chromium } = await import(playwright);
  const browser = await chromium.launch({
    executablePath, headless: true, chromiumSandbox: process.env.SIDECAR_CHROMIUM_NO_SANDBOX !== "1",
    args: ["--disable-background-networking", "--disable-quic", `--host-resolver-rules=MAP ur.io:80 ${address}, MAP * ~NOTFOUND, EXCLUDE ${hostname}`],
  });
  try {
    const origin = "http://ur.io";
    // runs in the page
    const part = ([id, whole]) => {
      const start = document.getElementById(id);
      // a guide's heading stands in a section of its own
      const held = [];
      for (let at = whole ? start : start?.closest("section"); at; at = whole ? null : at.nextElementSibling) held.push(at);
      const every = (selector) => held.flatMap((at) => [...(at.matches(selector) ? [at] : []), ...at.querySelectorAll(selector)]);
      const text = (at) => at.textContent.replace(/\s+/g, " ").trim();
      return {
        lang: document.documentElement.lang, dir: document.documentElement.dir, text: held.map(text).join(" "),
        commands: every('code[translate="no"]').flatMap((at) => at.textContent.split("\n").map((line) => line.replace(/\s+/g, " ").trim()).filter((line) => line !== "")), links: every("a[href]").map((at) => ({ href: at.getAttribute("href"), text: text(at) })),
        seen: held.length !== 0 && held.every((at) => at.checkVisibility()),
      };
    };
    const open = async (locale, path) => {
      const context = await browser.newContext({ locale, serviceWorkers: "block" });
      await context.route("**/*", (route) => new URL(route.request().url()).origin === origin ? route.continue() : route.abort());
      const page = await context.newPage();
      const answer = await page.goto(origin + path, { waitUntil: "load" });
      return { context, page, status: answer.status() };
    };
    const guide = async (locale) => {
      const { context, page, status } = await open(locale, asked.guide);
      const read = { status, path: new URL(page.url()).pathname, ...await page.evaluate(part, ["uninstall", false]) };
      await context.close();
      return read;
    };
    const scripts = {};
    for (const path of asked.scripts) {
      const { context, page } = await open("en-US", asked.guide);
      const downloads = [];
      page.on("download", (download) => downloads.push(download.url()));
      const [answer] = await Promise.all([
        page.waitForResponse((response) => new URL(response.url()).pathname === path),
        page.locator(`section:has(h2#uninstall) ~ section p a[href="${path}"]`).first().click(),
      ]);
      await page.waitForURL(origin + path);
      const headers = answer.headers();
      scripts[path] = {
        status: answer.status(), type: await page.evaluate(() => document.contentType + "; " + document.characterSet), disposition: headers["content-disposition"] ?? "",
        sniff: headers["x-content-type-options"] ?? "", body: await answer.text(), shown: await page.evaluate(() => document.body.textContent), downloads,
      };
      await context.close();
    }
    const pages = {};
    for (const path of asked.pages) {
      const { context, page, status } = await open("en-US", path);
      const body = await page.evaluate(() => {
        document.body.id ||= "whole-page";
        return document.body.id;
      });
      pages[path] = { status, ...await page.evaluate(part, [body, true]), box: await page.evaluate(part, ["install-cli", true]) };
      await context.close();
    }
    const locales = {};
    for (const locale of asked.locales) locales[locale] = await guide(locale);
    return { guide: await guide("en-US"), scripts, pages, locales };
  } finally {
    await browser.close();
  }
};

console.log(JSON.stringify(await (mode === "headless" ? visitWithBrowser() : visitWithNode())));
