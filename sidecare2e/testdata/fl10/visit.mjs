// FL-10's visitor: reads "Where your words go" on ur.io's Bot page and on its security page, in each language the
// security page offers, and prints what the tables showed as one line of json, which the test judges.
//
//   node visit.mjs node     <host:port of the site>                                         the pages with no browser
//   node visit.mjs headless <host:port of the site> <playwright/index.mjs> <the browser>    in a browser
import http from "node:http";

const [mode, address, playwright, executablePath] = process.argv.slice(2);
const [hostname, port] = address.split(":");

const words = (text) => text.replace(/\s+/g, " ").trim();
const named = { amp: "&", lt: "<", gt: ">", quot: '"', "#39": "'", nbsp: " " };
const decoded = (html) => words(html.replace(/<[^>]+>/g, "")
  .replace(/&(#x[0-9a-f]+|#\d+|\w+);/gi, (all, name) => named[name] ??
    (name[0] === "#" ? String.fromCodePoint(name[1].toLowerCase() === "x" ? parseInt(name.slice(2), 16) : Number(name.slice(1))) : all)));

const visitWithNode = async () => {
  const get = (path) => new Promise((resolve, reject) => {
    http.get({ hostname, port, path, headers: { Host: "ur.io" } }, (answer) => {
      const parts = [];
      answer.on("data", (part) => parts.push(part));
      answer.on("end", () => resolve({ status: answer.statusCode, body: Buffer.concat(parts).toString("utf8") }));
      answer.on("error", reject);
    }).on("error", reject);
  });
  const rows = (table) => Array.from((table.split("<tbody")[1] ?? "").matchAll(/<tr\b[^>]*>([\s\S]*?)<\/tr>/g),
    ([, row]) => Array.from(row.matchAll(/<(th|td)\b[^>]*>([\s\S]*?)<\/\1>/g), ([, , cell]) => decoded(cell)));
  const bot = await get("/bot");
  const security = await get("/security");
  const [, after = ""] = security.body.split(/<section\b[^>]*\bid="where-your-words-go"[^>]*>/);
  const [section, rest = ""] = after.split("</section>");
  const languages = {};
  for (const [, lang, table] of section.matchAll(/<div lang="([^"]+)"[^>]*>([\s\S]*?)<\/table>/g)) languages[lang] = { Picked: rows(table) };
  const heading = rest.match(/<h2\b[^>]*>([\s\S]*?)<\/h2>([\s\S]*?)(?=<h2\b)/);
  return {
    Bot: { Status: bot.status, Rows: rows(bot.body.match(/<table\b[^>]*\bdata-bot-words\b[^>]*>[\s\S]*?<\/table>/)?.[0] ?? "") },
    Security: {
      Status: security.status, Languages: languages, Next: decoded(heading?.[1] ?? ""),
      Button: decoded(heading?.[2].match(/<button\b[^>]*>([\s\S]*?)<\/button>/)?.[1] ?? ""),
    },
  };
};

const visitWithBrowser = async () => {
  const { chromium } = await import(playwright);
  const browser = await chromium.launch({
    executablePath, headless: true, chromiumSandbox: process.env.SIDECAR_CHROMIUM_NO_SANDBOX !== "1",
    args: ["--disable-background-networking", "--disable-quic", `--host-resolver-rules=MAP ur.io:80 ${address}, MAP * ~NOTFOUND, EXCLUDE ${hostname}`],
  });
  try {
    const origin = "http://ur.io";
    const context = await browser.newContext({ locale: "en-US", serviceWorkers: "block" });
    await context.route("**/*", (route) => new URL(route.request().url()).origin === origin ? route.continue() : route.abort());
    const open = async (path) => {
      const page = await context.newPage();
      const answer = await page.goto(origin + path, { waitUntil: "load" });
      return { page, status: answer.status() };
    };
    // Runs in the page: the rows of the one table a reader sees there.
    const shown = (selector) => {
      const seen = [...document.querySelectorAll(selector)].filter((table) => table.checkVisibility());
      if (seen.length !== 1) return [];
      return Array.from(seen[0].tBodies[0].rows, (row) => Array.from(row.cells, (cell) => cell.textContent.replace(/\s+/g, " ").trim()));
    };
    const bot = await open("/bot");
    // the page's island has taken over from the served page
    await bot.page.waitForFunction(() => document.querySelector("[data-bot-words]") && !document.querySelector("[data-bot-words]").closest("astro-island[ssr]"));
    const security = await open("/security");
    const offered = await security.page.locator("[data-words] option").evaluateAll((options) => options.map((option) => option.value));
    const languages = {};
    for (const lang of offered) {
      await security.page.locator("[data-words] select").selectOption(lang);
      const linked = await open("/security?lang=" + lang);
      languages[lang] = { Picked: await security.page.evaluate(shown, "[data-words] table"), Linked: await linked.page.evaluate(shown, "[data-words] table") };
      await linked.page.close();
    }
    const next = await security.page.evaluate(() => {
      const text = (at) => at?.checkVisibility() ? at.textContent.replace(/\s+/g, " ").trim() : "";
      const section = document.querySelector("#where-your-words-go");
      const headings = [...document.querySelectorAll("h2")];
      const heading = headings.find((at) => !section.contains(at) && section.compareDocumentPosition(at) & Node.DOCUMENT_POSITION_FOLLOWING);
      let button = heading;
      while (button && !button.querySelector("button")) button = button.nextElementSibling?.matches("h2") ? null : button.nextElementSibling;
      return { Next: text(heading), Button: text(button?.querySelector("button")) };
    });
    return { Bot: { Status: bot.status, Rows: await bot.page.evaluate(shown, "[data-bot-words]") }, Security: { Status: security.status, Languages: languages, ...next } };
  } finally {
    await browser.close();
  }
};

console.log(JSON.stringify(await (mode === "headless" ? visitWithBrowser() : visitWithNode())));
