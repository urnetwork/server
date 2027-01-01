// SITE-7's visitor: opens ur.io/cli, reads it, copies the install box, follows every link of the page and of the docs' index
// for the CLI, opens the page once more in each locale, and prints what it saw as one line of json, which the test judges.
//
//   node visit.mjs node     <host:port of the site>                                         the pages with no browser
//   node visit.mjs headless <host:port of the site> <playwright/index.mjs> <the browser>    in a browser
//
// Stdin holds {"page", "docs", "agents", "sitemap": paths, "locales": [tags]}: agents is the page's markdown twin, and docs
// what the paths of the CLI's docs start with.
import http from "node:http";
import { readFileSync } from "node:fs";

const [mode, address, playwright, executablePath] = process.argv.slice(2);
const asked = JSON.parse(readFileSync(0, "utf8"));
const [hostname, port] = address.split(":");

// A page is a tree of {tag, attrs, kids}, a text being a string, whether a browser drew it or the visitor read its bytes.
const VOID = new Set(["area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "source", "track", "wbr"]);
const RAW = new Set(["script", "style", "textarea", "title"]);
const NAMED = { amp: "&", lt: "<", gt: ">", quot: '"', nbsp: " " };
const decoded = (text) => text.replace(/&(#x[0-9a-f]+|#\d+|\w+);/gi, (all, name) => NAMED[name] ??
  (name[0] === "#" ? String.fromCodePoint(name[1].toLowerCase() === "x" ? parseInt(name.slice(2), 16) : Number(name.slice(1))) : all));
function parsed(html) {
  const root = { tag: "", attrs: {}, kids: [] };
  const open = [root];
  const token = /<!--[\s\S]*?-->|<!doctype[^>]*>|<\/([a-z][\w-]*)\s*>|<([a-z][\w-]*)((?:\s+[^\s=>\/]+(?:\s*=\s*(?:"[^"]*"|'[^']*'|[^\s>]+))?)*)\s*\/?>|[^<]+|</gi;
  for (let found = token.exec(html); found; found = token.exec(html)) {
    const [whole, end, start, attrs] = found;
    if (end) {
      const at = open.findLastIndex((node) => node.tag === end.toLowerCase());
      if (at > 0) open.length = at;
    } else if (start) {
      const node = { tag: start.toLowerCase(), attrs: {}, kids: [] };
      for (const [, name, quoted, single, bare] of attrs.matchAll(/([^\s=>\/]+)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+)))?/g)) node.attrs[name] = decoded(quoted ?? single ?? bare ?? "");
      open.at(-1).kids.push(node);
      if (RAW.has(node.tag)) {
        const close = html.toLowerCase().indexOf("</" + node.tag, token.lastIndex);
        node.kids.push(html.slice(token.lastIndex, close));
        token.lastIndex = close;
      }
      if (!VOID.has(node.tag)) open.push(node);
    } else if (!whole.startsWith("<!")) open.at(-1).kids.push(decoded(whole));
  }
  return root;
}
// runs in a browser's page: the same tree, without what its body does not show
function drawn() {
  // a box of no size of its own (display: contents) counts as not visible, and shows what is in it
  const shows = (node) => node.closest("head") || node.checkVisibility() || getComputedStyle(node).display === "contents";
  const tree = (node) => ({
    tag: node.localName,
    attrs: Object.fromEntries(Array.from(node.attributes, ({ name, value }) => [name, value])),
    kids: Array.from(node.childNodes).flatMap((kid) => kid.nodeType === Node.TEXT_NODE ? [kid.data] :
      kid.nodeType === Node.ELEMENT_NODE && shows(kid) ? [tree(kid)] : []),
  });
  return { tag: "", attrs: {}, kids: [tree(document.documentElement)] };
}

const all = (node, wants) => node.kids.flatMap((kid) => typeof kid === "string" ? [] : [...(wants(kid) ? [kid] : []), ...all(kid, wants)]);
const tagged = (node, ...tags) => all(node, ({ tag }) => tags.includes(tag));
const byId = (node, id) => all(node, ({ attrs }) => attrs.id === id)[0];
const INLINE = new Set(["a", "abbr", "b", "code", "em", "i", "kbd", "small", "span", "strong", "sub", "sup", "wbr"]);
// what a person reads of a node, the marks a screen reader skips aside
const classed = (node, name) => (node.attrs.class ?? "").split(" ").includes(name);
const words = (node) => node === undefined ? "" : (function read(at) {
  return at.kids.map((kid) => typeof kid === "string" ? kid :
    kid.attrs["aria-hidden"] === "true" || ["script", "style", "template", "noscript", "svg", "button"].includes(kid.tag) ? "" :
      INLINE.has(kid.tag) ? read(kid) : ` ${read(kid)} `).join("");
})(node).replace(/\s+/g, " ").trim();
const links = (node) => tagged(node, "a").filter(({ attrs }) => attrs.href !== undefined).map((at) => ({ href: at.attrs.href, text: words(at) }));
// the commands of ur among lines of code, each once and without the comment after it
const COMMAND = /^ur(?: [a-z-].*)?$/;
const commandsOf = (lines) => [...new Set(lines.map((line) => line.replace(/\s+# .*$/, "").trim()).filter((line) => COMMAND.test(line)))];

function read(page) {
  const html = tagged(page, "html")[0];
  const main = all(page, (node) => classed(node, "page-opaque") && classed(node, "cli"))[0];
  if (!main) return { lang: html?.attrs.lang ?? "", dir: html?.attrs.dir ?? "", title: words(tagged(page, "h1")[0]), text: words(tagged(page, "body")[0]), links: links(page) };
  const box = byId(main, "install-cli");
  // an island fills in after the page is read, at a time of its own
  const still = (node) => ({ ...node, kids: node.kids.flatMap((kid) => typeof kid === "string" ? [kid] : kid.tag === "astro-island" ? [] : [still(kid)]) });
  return {
    lang: html.attrs.lang, dir: html.attrs.dir, title: words(tagged(main, "h1")[0]), text: words(still(main)),
    // what no locale translates is a command, a name or a file
    commands: commandsOf(all(main, ({ tag, attrs }) => tag === "code" || attrs.translate === "no").flatMap((at) => textOf(at).split("\n"))),
    links: links(main),
    anchors: all(main, ({ attrs }) => attrs.id !== undefined).map(({ attrs }) => attrs.id),
    robots: tagged(page, "meta").filter(({ attrs }) => attrs.name === "robots").map(({ attrs }) => attrs.content).join(" "),
    notice: all(main, ({ attrs }) => attrs["data-cli-release-notice"] !== undefined).map(words).join(" "),
    install: { commands: tagged(box, "code").map(textOf), copied: "", said: "" },
    honesty: all(main, ({ attrs }) => attrs["data-honesty-line"] !== undefined).map(words).join(" "),
  };
}
// a node's own characters, line breaks and all
const textOf = (node) => node.kids.map((kid) => typeof kid === "string" ? kid : textOf(kid)).join("");
const shell = (page) => all(page, ({ attrs }) => attrs["data-cli-install"] !== undefined)[0];

// one request to ur.io's Nginx, as the lb passes it on
const fetched = (path, headers) => new Promise((resolve, reject) => {
  const sent = http.request({ hostname, port, path, headers: { ...headers, host: "ur.io", "accept-encoding": "identity" } }, (answer) => {
    const parts = [];
    answer.on("data", (part) => parts.push(part));
    answer.on("end", () => resolve({ status: answer.statusCode, headers: answer.headers, body: Buffer.concat(parts) }));
    answer.on("error", reject);
  });
  sent.on("error", reject);
  sent.end();
});

const visitWithNode = async () => {
  const open = async (path, locale) => {
    const { status, body } = await fetched(path, { "accept-language": locale ?? "en" });
    const seen = { status, path, ...read(parsed(body.toString("utf8"))) };
    // what the box's button copies
    if (seen.install) seen.install.copied = shell(parsed(body.toString("utf8"))).attrs["data-cli-install"];
    return seen;
  };
  return { open, follow: open, close: async () => {} };
};

const visitWithBrowser = async () => {
  const { chromium } = await import(playwright);
  const origin = "https://ur.io";
  const browser = await chromium.launch({
    executablePath, headless: true, chromiumSandbox: process.env.SIDECAR_CHROMIUM_NO_SANDBOX !== "1",
    args: ["--disable-background-networking", "--disable-quic", "--host-resolver-rules=MAP * ~NOTFOUND"],
  });
  const within = async (path, locale, act) => {
    const context = await browser.newContext({ locale: locale ?? "en-US", serviceWorkers: "block" });
    try {
      await context.grantPermissions(["clipboard-read", "clipboard-write"], { origin });
      // The page is ur.io's over https, as the clipboard asks: the visitor stands where the lb ends the TLS.
      await context.route("**/*", async (route) => {
        const { origin: site, pathname, search } = new URL(route.request().url());
        if (site !== origin) return route.abort();
        const { status, headers: { "transfer-encoding": _, connection: __, ...headers }, body } = await fetched(pathname + search, route.request().headers());
        return route.fulfill({ status, headers, body });
      });
      const page = await context.newPage();
      const answer = await page.goto(origin + path, { waitUntil: "load" });
      return await act(page, answer);
    } finally {
      await context.close();
    }
  };
  const seen = async (page, status) => ({ status, path: new URL(page.url()).pathname, ...read(await page.evaluate(drawn)) });
  return {
    open: (path, locale) => within(path, locale, async (page, answer) => {
      const found = await seen(page, answer.status());
      if (!locale) {
        // the button shows once it copies, and what it says goes again after two seconds, so its first word is caught
        const button = page.locator("[data-cli-install] [data-cli-copy]");
        await button.locator("[role=status]").evaluate((at) => {
          window.copySaid = new Promise((resolve) => new MutationObserver((_, watch) => { watch.disconnect(); resolve(at.textContent); }).observe(at, { childList: true, characterData: true, subtree: true }));
        });
        await button.click();
        found.install.said = await page.evaluate(() => window.copySaid);
        found.install.copied = await page.evaluate(() => navigator.clipboard.readText());
      }
      return found;
    }),
    follow: (href) => within(asked.page, undefined, async (page) => {
      const [answer] = await Promise.all([
        page.waitForResponse((response) => new URL(response.url()).pathname === href),
        page.locator(`.cli a[href="${href}"]`).first().click(),
      ]);
      await page.waitForURL(origin + href);
      await page.waitForLoadState("load");
      return seen(page, answer.status());
    }),
    close: () => browser.close(),
  };
};

const visitor = await (mode === "headless" ? visitWithBrowser() : visitWithNode());
try {
  const page = await visitor.open(asked.page);
  const text = async (path) => {
    const { status, body } = await fetched(path, {});
    return { status, path, text: body.toString("utf8") };
  };
  const followed = {};
  const guides = {};
  for (const { href } of page.links ?? []) {
    // a link of the picture goes to a part of the same page
    followed[href] ??= href.startsWith("#") ? { status: page.anchors.includes(href.slice(1)) ? 200 : 404, path: href } : await visitor.follow(href);
    // the docs' index leads to a guide or a command's page, each asked for once
    for (const { href: guide } of followed[href].links ?? []) {
      if (guides[guide] || !guide.startsWith(asked.docs)) continue;
      const { status, path, text: html } = await text(guide);
      guides[guide] = { status, path, ...read(parsed(html)), links: undefined };
    }
    delete followed[href].links;
  }
  const agents = await text(asked.agents);
  // code in Markdown: a block between fences, or a few words between backticks
  agents.commands = commandsOf([...agents.text.matchAll(/```\w*\n([\s\S]*?)```|`([^`\n]+)`/g)].flatMap(([, block, code]) => (block ?? code).split("\n")));
  const listed = (await text(asked.sitemap)).text;
  const locales = {};
  for (const locale of asked.locales) locales[locale] = await visitor.open(asked.page, locale);
  console.log(JSON.stringify({ page, followed, guides, agents, sitemap: listed, locales }));
} finally {
  await visitor.close();
}
