// SITE-1's visitors: a computer's browser and a phone's open ur.io's pages and the addresses that lead to it, and print
// what the pages showed as one line of json, which the test judges.
//
//   node visit.mjs <host:port of ur.io's Nginx> <playwright/index.mjs> <the browser>
//
// Stdin holds {"old": [addresses that lead to the web app]}. The browser asks for the public addresses, as https, and
// each request is answered from that Nginx with the address's Host, as the load balancer does. Any other host is outside
// and is named, not reached.
import http from "node:http";
import { readFileSync } from "node:fs";

const [address, playwright, executablePath] = process.argv.slice(2);
const asked = JSON.parse(readFileSync(0, "utf8"));
const [hostname, port] = address.split(":");
const site = "https://ur.io";
const served = new Set(["ur.io", ...asked.old.map((old) => new URL(old).hostname)]);

const answer = ({ method, url, headers, body }) => new Promise((resolve, reject) => {
  const { host, pathname, search } = new URL(url);
  const sent = http.request({ hostname, port, path: pathname + search, method, headers: { ...headers, host } }, (answer) => {
    const parts = [];
    answer.on("data", (part) => parts.push(part));
    answer.on("end", () => resolve({ status: answer.statusCode, headers: answer.headers, body: Buffer.concat(parts) }));
    answer.on("error", reject);
  });
  sent.on("error", reject);
  sent.end(body);
});

const { chromium } = await import(playwright);
const browser = await chromium.launch({
  executablePath, headless: true, chromiumSandbox: process.env.SIDECAR_CHROMIUM_NO_SANDBOX !== "1",
  args: ["--disable-background-networking", "--disable-quic", "--host-resolver-rules=MAP * ~NOTFOUND"],
});

// Stands in for Apple's own page, which opens in a window of its own, and for the api that Apple posts its answer to: a
// click there comes back to ur.io's callback page with the request's state and a synthetic token for its nonce.
const applePage = "https://appleid.apple.com/auth/authorize";
const appleAsked = {};
const appleStandIn = (url) => {
  const asked = new URL(url).searchParams;
  const part = (claims) => Buffer.from(JSON.stringify(claims)).toString("base64url");
  appleAsked.return = asked.get("redirect_uri");
  appleAsked.given = [part({ alg: "none" }), part({ iss: "https://appleid.apple.com", aud: asked.get("client_id"), sub: "synthetic", nonce: asked.get("nonce") }), "synthetic"].join(".");
  const back = `${site}/auth/apple/callback#${new URLSearchParams({ state: asked.get("state"), id_token: appleAsked.given })}`;
  return `<!doctype html><title>Apple</title><a href="${back.replaceAll("&", "&amp;")}">Continue</a>`;
};

const computer = { viewport: { width: 1280, height: 800 } };
const phone = { viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, deviceScaleFactor: 3 };

// Opens an address and answers its page, the hosts outside ur.io it asked for, and what its policy refused. The
// redirects before the page are followed here, since Playwright answers no request that a redirect led to.
const open = async (device, url) => {
  const hops = [];
  for (;;) {
    const { status, headers } = await answer({ method: "GET", url, headers: {} });
    if (status < 300 || 400 <= status || hops.length === 5) break;
    hops.push({ status, to: headers.location });
    url = new URL(headers.location, url).href;
  }
  const context = await browser.newContext({ ...device, locale: "en-US", serviceWorkers: "block" });
  const outside = [], refused = [];
  let page;
  await context.route("**/*", async (route) => {
    const request = route.request();
    if (request.url().split("?")[0] === applePage && request.isNavigationRequest() && request.frame().page() !== page) {
      return route.fulfill({ contentType: "text/html", body: appleStandIn(request.url()) });
    }
    if (!served.has(new URL(request.url()).hostname)) {
      outside.push({ url: request.url().split("?")[0], type: request.resourceType() });
      return route.abort();
    }
    return route.fulfill(await answer({ method: request.method(), url: request.url(), headers: request.headers(), body: request.postDataBuffer() ?? undefined }));
  });
  await context.addInitScript(() => {
    document.addEventListener("securitypolicyviolation", (event) => console.error("securitypolicyviolation " + event.effectiveDirective + " " + event.blockedURI));
  });
  page = await context.newPage();
  page.on("console", (message) => { if (message.text().startsWith("securitypolicyviolation ")) refused.push(message.text().slice("securitypolicyviolation ".length)); });
  const response = await page.goto(url, { waitUntil: "load" });
  return { context, page, status: response.status(), policy: response.headers()["content-security-policy"] ?? "", outside, refused, hops };
};

const words = (text) => text.replace(/\s+/g, " ").trim();
// What a page's part with this data-acceptance shows, once it is there.
const part = async (page, name) => {
  const shown = page.locator(`[data-acceptance="${name}"]`);
  await shown.waitFor({ state: "visible", timeout: 60_000 });
  return shown;
};
const links = (shown) => shown.locator("a[href]").evaluateAll((every) => every.map((each) => ({ href: each.href, text: each.textContent.trim() })));
const report = ({ page, status, policy, outside, refused, hops }) => ({ status, at: page.url(), policy, outside, refused, hops });

try {
  const said = { old: {} };
  for (const old of asked.old) {
    for (const [name, device] of Object.entries({ computer, phone })) {
      const opened = await open(device, old);
      await part(opened.page, name === "phone" ? "app-phone" : "app-signed-out");
      (said.old[old] ??= {})[name] = report(opened);
      await opened.context.close();
    }
  }

  const app = await open(computer, site + "/app");
  const signedOut = await part(app.page, "app-signed-out");
  // the install command shows once the page has read that there is a release
  await signedOut.locator('[data-acceptance="app-signed-out-cli"][data-ready]').waitFor({ state: "visible", timeout: 60_000 });
  said.app = {
    text: words(await signedOut.innerText()), codes: await signedOut.locator("code").allInnerTexts(), links: await links(signedOut),
    scripts: await app.page.locator("script[src]").evaluateAll((every) => every.map((each) => each.src)),
  };
  await signedOut.getByRole("button", { name: "Sign in with URnetwork" }).click();
  const dialog = app.page.locator('[data-acceptance="connect-dialog"]');
  await dialog.waitFor({ timeout: 60_000 });
  await app.page.waitForLoadState("networkidle");
  said.app = { ...said.app, dialog: words(await dialog.innerText()), ...report(app) };
  // Sign in with Apple, whose script the web app does not run: Apple's own page, in a window of its own, comes back to
  // ur.io, which hands the web app Apple's token, and the web app signs in with it
  const signIn = app.page.waitForRequest((request) => request.method() === "POST" && new URL(request.url()).pathname === "/auth/login", { timeout: 60_000 });
  // awaited last: a step before it that fails closes the browser, and its error is the one to show
  signIn.catch(() => {});
  const opening = app.page.waitForEvent("popup", { timeout: 60_000 });
  await dialog.locator('[data-acceptance="login-apple"]').click();
  const apple = await opening;
  const closed = apple.waitForEvent("close", { timeout: 60_000 });
  closed.catch(() => {});
  // the window closes itself on the sign-in, at times before the click has returned
  await apple.getByRole("link", { name: "Continue" }).click().catch((error) => {
    if (!apple.isClosed()) throw error;
  });
  await closed;
  const { auth_jwt_type, auth_jwt } = JSON.parse((await signIn).postData());
  said.app.apple = { ...appleAsked, type: auth_jwt_type, token: auth_jwt };
  await app.context.close();

  // a step from the web app to another page of the site loads that page under its own headers
  const leaving = await open(computer, site + "/app");
  const reached = leaving.page.waitForResponse((response) => response.request().isNavigationRequest() && new URL(response.url()).pathname === "/install", { timeout: 60_000 });
  await (await part(leaving.page, "app-signed-out")).locator('a[href="/install"]').click();
  said.app.left = (await reached).headers()["content-security-policy"] ?? "";
  await leaving.context.close();

  const handset = await open(phone, site + "/app");
  const phoneApp = await part(handset.page, "app-phone");
  said.phone = { text: words(await phoneApp.innerText()), links: await links(phoneApp), signIn: await handset.page.locator('[data-acceptance="app-signed-out"]').count(), ...report(handset) };
  await handset.context.close();

  // the landing page's first screen, in both sizes: what is between its headline and its one button
  said.home = {};
  for (const [name, device] of Object.entries({ computer, phone })) {
    const home = await open(device, site + "/");
    const button = home.page.locator("h1 ~ * button, h1 ~ button").first();
    await button.waitFor({ state: "visible", timeout: 60_000 });
    said.home[name] = await home.page.evaluate(() => {
      const heading = document.querySelector("h1");
      const button = document.querySelector("h1 ~ * button, h1 ~ button");
      const after = (at, other) => (at.compareDocumentPosition(other) & Node.DOCUMENT_POSITION_FOLLOWING) !== 0;
      const between = [];
      const walk = document.createTreeWalker(document.body, NodeFilter.SHOW_ELEMENT | NodeFilter.SHOW_TEXT);
      for (let at = walk.nextNode(); at; at = walk.nextNode()) {
        if (!after(heading, at) || heading.contains(at) || !after(at, button) || at.contains(button)) continue;
        const text = at.nodeType === Node.TEXT_NODE ? at.textContent.trim() : "";
        if (text) between.push(text);
        else if (at.nodeType === Node.ELEMENT_NODE && at.matches("img, svg, picture, video, canvas, a, button")) between.push(`<${at.localName}>`);
      }
      return { heading: heading.textContent.trim(), button: button.textContent.trim(), between };
    });
    await home.context.close();
  }

  const install = await open(computer, site + "/install");
  said.install = { audit: await links(install.page.locator("body")), ...report(install) };
  said.install.audit = said.install.audit.filter(({ href }) => new URL(href).pathname === "/audit");
  await install.context.close();
  console.log(JSON.stringify(said));
} finally {
  await browser.close();
}
