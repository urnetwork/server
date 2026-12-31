// SITE-7's visitor: opens ur.io/cli, reads it, copies the install box, follows every link of its boxes, opens it once more
// in each locale, and prints what it saw as one line of json, which the test judges.
//
//   node visit.mjs node     <host:port of the site>                                         the pages with no browser
//   node visit.mjs headless <host:port of the site> <playwright/index.mjs> <the browser>    in a browser
//
// Stdin holds {"page": path, "locales": [tags]}.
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
// runs in a browser's page: the same tree, without what it does not show
function drawn() {
  // a box of no size of its own (display: contents) counts as not visible, and shows what is in it
  const shows = (node) => node.localName === "head" || node.checkVisibility() || getComputedStyle(node).display === "contents";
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
// a part of the page by its heading, with nothing in it where the page has no such part
const under = (page, heading) => all(page, ({ tag, attrs }) => tag === "section" && attrs["aria-labelledby"] === heading)[0] ?? { tag: "", attrs: {}, kids: [] };

function read(page) {
  const html = tagged(page, "html")[0];
  const main = all(page, (node) => classed(node, "page-opaque") && classed(node, "cli"))[0];
  if (!main) return { lang: html?.attrs.lang ?? "", dir: html?.attrs.dir ?? "", title: words(tagged(page, "h1")[0]), text: words(tagged(page, "body")[0]) };
  const describes = (at) => words(at.attrs["aria-describedby"] ? byId(main, at.attrs["aria-describedby"]) : undefined);
  // a card's sentence, beside the label over its title
  const says = (at) => words(tagged(at, "p").find((node) => !classed(node, "cli-label")));
  const box = byId(main, "install-cli");
  // an island fills in after the page is read, at a time of its own
  const still = (node) => ({ ...node, kids: node.kids.flatMap((kid) => typeof kid === "string" ? [kid] : kid.tag === "astro-island" ? [] : [still(kid)]) });
  return {
    lang: html.attrs.lang, dir: html.attrs.dir, title: words(tagged(main, "h1")[0]), text: words(still(main)),
    points: all(main, ({ attrs }) => attrs["data-cli-point"] !== undefined).map((at) => ({
      key: at.attrs["data-cli-point"], title: words(tagged(at, "h2")[0]), text: says(at),
      figure: at.attrs["data-cli-claim-figure"] ?? "", basis: at.attrs["data-cli-claim-basis"] ?? "", note: describes(at),
    })),
    works: all(under(main, "compatibility-title"), (node) => classed(node, "cli-works-row")).map((at) => ({
      title: words(tagged(at, "h3")[0]), text: words(at), names: tagged(at, "li").map((name) => ({ text: words(name), note: describes(name) })),
    })),
    boxes: tagged(under(main, "tools-title"), "article").map((at) => ({ label: words(tagged(at, "h4")[0]), text: says(at), links: links(at) })),
    topics: links(under(main, "docs-title")),
    notice: all(main, ({ attrs }) => attrs["data-cli-release-notice"] !== undefined).map(words).join(" "),
    install: { text: words(box), commands: tagged(box, "code").map(textOf), links: links(box), copied: "", said: "" },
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
  const followed = {};
  if (page.boxes) {
    // the install script is what the box's command fetches, no page to read
    const guides = [...page.boxes.flatMap((box) => box.links), ...page.install.links, ...page.topics].filter(({ href }) => href.startsWith("/docs/"));
    for (const { href } of guides) followed[href] ??= await visitor.follow(href);
  }
  const locales = {};
  for (const locale of asked.locales) locales[locale] = await visitor.open(asked.page, locale);
  console.log(JSON.stringify({ page, followed, locales }));
} finally {
  await visitor.close();
}
