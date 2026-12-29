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
// The site goes by the system a browser names, and never by its window's width (DESIGN-UI.md, D-UI-106).
const small = { viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, deviceScaleFactor: 3 };
const phones = {
  iphone: { ...small, userAgent: "Mozilla/5.0 (iPhone; CPU iPhone OS 18_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.5 Mobile/15E148 Safari/604.1" },
  android: { ...small, userAgent: "Mozilla/5.0 (Linux; Android 10; K) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Mobile Safari/537.36" },
};
const phone = phones.iphone;
// an iPad that asks for desktop pages: it says that it is a Mac, and has the touch that no Mac has
const tablet = { viewport: { width: 1024, height: 1366 }, hasTouch: true, touchPoints: 5,
  userAgent: "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.5 Safari/605.1.15" };

// Opens an address and answers its page, the hosts outside ur.io it asked for, and what its policy refused. The
// redirects before the page are followed here, since Playwright answers no request that a redirect led to. A visit in
// kept, the context of one before, is a new tab of the same browser.
const open = async ({ touchPoints, blocked, ...device }, url, kept) => {
  const hops = [];
  for (;;) {
    const { status, headers } = await answer({ method: "GET", url, headers: {} });
    if (status < 300 || 400 <= status || hops.length === 5) break;
    hops.push({ status, to: headers.location });
    url = new URL(headers.location, url).href;
  }
  const outside = [], refused = [];
  let page;
  if (kept) {
    page = await kept.newPage();
    const response = await page.goto(url, { waitUntil: "load" });
    return { context: kept, page, status: response.status(), policy: response.headers()["content-security-policy"] ?? "", outside, refused, hops };
  }
  const context = await browser.newContext({ ...device, locale: "en-US", serviceWorkers: "block" });
  if (touchPoints) await context.addInitScript((points) => Object.defineProperty(Navigator.prototype, "maxTouchPoints", { get: () => points }), touchPoints);
  // the person's setting that refuses a site its storage
  if (blocked) await context.addInitScript(() => {
    for (const area of ["localStorage", "sessionStorage"]) {
      Object.defineProperty(window, area, { get() { throw new DOMException("The operation is insecure.", "SecurityError"); } });
    }
  });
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
// The web app's first page. A computer is offered its desktop app before it (sidecar's owner decision 1138), whose words are
// kept as suggested, and goes on with the web app.
const webApp = async (opened, remember = false) => {
  const choice = await part(opened.page, "app-desktop-choice");
  opened.suggested = words(await choice.innerText());
  if (remember) await choice.getByRole("checkbox", { name: "Remember my choice" }).check();
  await choice.getByRole("button", { name: "Use the web app" }).click();
  return part(opened.page, "app-signed-out");
};
// Which of its first pages the web app shows.
const firstPage = async (page, timeout = 60_000) => {
  const shown = page.locator(["app-desktop-choice", "app-signed-out", "app-phone"].map((name) => `[data-acceptance="${name}"]`).join(", ")).first();
  await shown.waitFor({ state: "visible", timeout });
  return shown.getAttribute("data-acceptance");
};
const links = (shown) => shown.locator("a[href]").evaluateAll((every) => every.map((each) => ({ href: each.href, text: each.textContent.trim() })));
const report = ({ page, status, policy, outside, refused, hops, suggested }) => ({ status, at: page.url(), policy, outside, refused, hops, suggested });

try {
  const said = { old: {} };
  for (const old of asked.old) {
    for (const [name, device] of Object.entries({ computer, phone })) {
      const opened = await open(device, old);
      await (name === "phone" ? part(opened.page, "app-phone") : webApp(opened));
      (said.old[old] ??= {})[name] = report(opened);
      await opened.context.close();
    }
  }

  const app = await open(computer, site + "/app");
  const signedOut = await webApp(app);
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
  await (await webApp(leaving)).locator('a[href="/install"]').click();
  said.app.left = (await reached).headers()["content-security-policy"] ?? "";
  await leaving.context.close();

  // the suggestion comes again at a new visit, until the person has "Remember my choice" ticked
  const asks = await open(computer, site + "/app");
  await webApp(asks);
  const again = await open(computer, site + "/app", asks.context);
  said.suggestion = { again: await firstPage(again.page) };
  await webApp(again, true);
  said.suggestion.remembered = await firstPage((await open(computer, site + "/app", asks.context)).page);
  await asks.context.close();
  // who else gets it, and which addresses never ask
  for (const [name, [device, path]] of Object.entries({
    narrow: [{ viewport: small.viewport }, "/app"], tablet: [tablet, "/app"],
    signIn: [computer, "/app?code=synthetic&state=synthetic"], invitation: [computer, "/app#ur-invite=synthetic"],
  })) {
    const opened = await open(device, site + path);
    said.suggestion[name] = await firstPage(opened.page);
    await opened.context.close();
  }
  const blocked = await open({ ...computer, blocked: true }, site + "/app");
  await part(blocked.page, "app-desktop-choice");
  await blocked.page.getByRole("button", { name: "Use the web app" }).click();
  // "" for a page with none of them, which is the case's to judge and ends no other visit
  said.suggestion.blocked = await firstPage(blocked.page, 20_000).catch(() => "");
  await blocked.context.close();

  said.phones = {};
  for (const [name, device] of Object.entries(phones)) {
    const handset = await open(device, site + "/app");
    const shown = await part(handset.page, "app-phone");
    said.phones[name] = { text: words(await shown.innerText()), links: await links(shown), signIn: await handset.page.locator('[data-acceptance="app-signed-out"]').count(), ...report(handset) };
    await handset.context.close();
  }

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
