import { createHash } from "node:crypto";
import { readFile } from "node:fs/promises";
import { pathToFileURL } from "node:url";

class JourneyFailure extends Error {}
function check(condition, message) {
  if (!condition) throw new JourneyFailure(message);
}

const sessionCookie = "__Host-ur-session";
const callbackPath = "/.well-known/ur/callback";
const timeout = 20_000;

let browser;
let step = "fixture input";
const observed = [];
try {
  const entry = process.argv[2];
  const executable = process.argv[3];
  const config = JSON.parse(await readFile("/dev/stdin", "utf8"));
  const published = new URL(config.published);
  const issuer = new URL(config.issuer);
  for (const site of [published, issuer]) {
    check(site.protocol === "https:" && site.hostname.endsWith(".example"), "expected private HTTPS origin");
  }
  check(/^http:\/\/127\.0\.0\.1:\d+$/.test(config.proxy), "expected the private loopback tunnel");
  check(typeof config.email === "string" && config.email.length > 0 && typeof config.password === "string" && config.password.length > 0,
    "expected the fixture member's sign-in details");
  const appPage = new URL(config.pagePath, published);
  const websocket = new URL(config.websocketPath, published);
  websocket.protocol = "wss:";

  step = "Chromium launch";
  const { chromium } = await import(pathToFileURL(entry));
  browser = await chromium.launch({
    executablePath: executable,
    proxy: { server: config.proxy, bypass: "<-loopback>" },
    args: ["--disable-dev-shm-usage", "--disable-quic"],
    timeout,
  });
  const context = await browser.newContext();
  const page = await context.newPage();
  page.setDefaultTimeout(timeout);
  step = "Chromium response recording";
  const network = await context.newCDPSession(page);
  await network.send("Network.enable");
  await network.send("Network.configureDurableMessages", {
    maxTotalBufferSize: 2 * 1024 * 1024,
    maxResourceBufferSize: 256 * 1024,
  });
  const issuerPosts = new Map();
  const issuerResponses = new Map();
  const issuerBodies = new Map();
  network.on("Network.requestWillBeSent", ({ requestId, request }) => {
    const address = new URL(request.url);
    if (request.method === "POST" && address.origin === issuer.origin &&
      ["/oauth/consent", "/oauth/authorize"].includes(address.pathname)) {
      issuerPosts.set(requestId, address.pathname);
    }
  });
  network.on("Network.responseReceived", ({ requestId, response }) => {
    const pathname = issuerPosts.get(requestId);
    if (pathname && response.status === 200) issuerResponses.set(pathname, requestId);
  });
  async function readIssuerBody(requestId) {
    let payload;
    try {
      payload = await network.send("Network.getResponseBody", { requestId });
    } catch {
      return { status: "body-unavailable" };
    }
    try {
      const text = payload.base64Encoded ? Buffer.from(payload.body, "base64").toString("utf8") : payload.body;
      return { status: "ok", value: JSON.parse(text) };
    } catch {
      return { status: "invalid-json" };
    }
  }
  network.on("Network.loadingFinished", ({ requestId }) => {
    const pathname = issuerPosts.get(requestId);
    if (pathname && issuerResponses.get(pathname) === requestId) {
      issuerBodies.set(requestId, readIssuerBody(requestId));
    }
  });
  async function issuerBody(pathname) {
    const requestId = issuerResponses.get(pathname);
    if (!requestId) return { status: "response-missing" };
    const eager = await issuerBodies.get(requestId);
    return eager?.status === "ok" ? eager : readIssuerBody(requestId);
  }

  const responses = [];
  const pageErrors = [];
  page.on("response", (response) => {
    responses.push(response);
    const address = new URL(response.url());
    const method = response.request().method();
    if (address.origin === published.origin && [appPage.pathname, callbackPath].includes(address.pathname)) {
      observed.push(`${address.pathname === callbackPath ? "callback" : "file"} ${response.status()}`);
    }
    if (address.origin === issuer.origin && ["/auth/login", "/auth/login-with-password", "/oauth/authorize", "/oauth/consent", "/authorize"].includes(address.pathname)) {
      observed.push(`${method} ${address.pathname} ${response.status()}`);
    }
  });
  page.on("pageerror", (error) => pageErrors.push(error.name));

  step = "private HTTPS visit and stock authorization page";
  await page.goto(appPage.href, { waitUntil: "domcontentloaded", timeout });
  await page.getByRole("button", { name: "Sign in with URnetwork", exact: true }).click();
  const dialog = page.locator('[data-acceptance="connect-dialog"]');
  await dialog.locator('[data-acceptance="login-user-auth"]').fill(config.email);
  await dialog.locator('[data-acceptance="login-user-auth-submit"]').click();
  const password = dialog.locator('input[type="password"]');
  await password.fill(config.password);
  const [download] = await Promise.all([
    page.waitForResponse((response) => response.url() === appPage.href && response.ok(), { timeout }),
    password.press("Enter"),
  ]);
  await page.waitForURL(appPage.href, { waitUntil: "domcontentloaded", timeout });

  function seen(origin, path, method, status) {
    return responses.find((response) => {
      const address = new URL(response.url());
      return address.origin === origin && address.pathname === path && response.request().method() === method && response.status() === status;
    });
  }
  const initial = seen(published.origin, appPage.pathname, "GET", 302);
  const issuerRedirect = seen(issuer.origin, "/oauth/authorize", "GET", 302);
  const authPage = seen(issuer.origin, "/authorize", "GET", 200);
  check(initial && issuerRedirect && authPage, "the browser did not follow the publisher and issuer redirects");
  const authorization = new URL(issuerRedirect.url());
  check(authorization.searchParams.get("client_id") === published.origin &&
    authorization.searchParams.get("redirect_uri") === new URL(callbackPath, published).href &&
    authorization.searchParams.get("code_challenge_method") === "S256" &&
    authorization.searchParams.get("code_challenge") && authorization.searchParams.get("state"),
  "issuer did not receive the publisher's PKCE request");
  check(new URL(authPage.url()).search === authorization.search, "the shipped page did not receive the issuer's request");
  check(responses.some((response) => {
    const address = new URL(response.url());
    return address.origin === issuer.origin && address.pathname.startsWith("/_astro/") &&
      response.request().resourceType() === "script" && response.ok();
  }), "the browser did not load a shipped authorization module");

  step = "consent and publisher callback";
  const consent = seen(issuer.origin, "/oauth/consent", "POST", 200);
  const login = seen(issuer.origin, "/auth/login", "POST", 200);
  const passwordLogin = seen(issuer.origin, "/auth/login-with-password", "POST", 200);
  check(login && passwordLogin && consent && responses.indexOf(login) < responses.indexOf(passwordLogin) &&
    responses.indexOf(passwordLogin) < responses.indexOf(consent), "the browser did not sign in by password before consent");
  const authorize = seen(issuer.origin, "/oauth/authorize", "POST", 200);
  const callback = seen(published.origin, callbackPath, "GET", 302);
  check(consent && authorize && callback && responses.indexOf(consent) < responses.indexOf(authorize) &&
    responses.indexOf(authorize) < responses.indexOf(callback), "the browser did not complete the real consent and callback");
  const callbackRequest = new URL(callback.request().url());
  const redirectSource = download.request().redirectedFrom();
  const requestMatchesResponse = callbackRequest.href === callback.url();
  const requestRedirectedToPage = redirectSource?.url() === callbackRequest.href && download.request().url() === appPage.href;
  check(requestRedirectedToPage,
    `callback chain mismatch (request matches response ${requestMatchesResponse}, request redirected to file ${requestRedirectedToPage})`);
  const code = callbackRequest.searchParams.get("code");
  const hasCode = Boolean(code) && callbackRequest.searchParams.getAll("code").length === 1;
  const stateMatches = callbackRequest.searchParams.getAll("state").length === 1 &&
    callbackRequest.searchParams.get("state") === authorization.searchParams.get("state");
  const issuerMatches = callbackRequest.searchParams.getAll("iss").length === 1 &&
    callbackRequest.searchParams.get("iss") === issuer.origin;
  check(hasCode && stateMatches && issuerMatches,
    `callback parameter mismatch (code present ${hasCode}, state matches ${stateMatches}, issuer matches ${issuerMatches})`);

  const [consentBody, authorizationBody] = await Promise.all([issuerBody("/oauth/consent"), issuerBody("/oauth/authorize")]);
  check(consentBody.status === "ok" && authorizationBody.status === "ok",
    `issuer response capture failed (consent ${consentBody.status}, grant ${authorizationBody.status})`);
  const description = consentBody.value;
  check(description?.client_uri === published.origin && description.network_name && description.consent_required === false,
    "the issuer did not recognize the signed-in member and first-party publish");
  const grant = authorizationBody.value;
  check(typeof grant?.redirect_uri === "string", "the issuer grant lacked a redirect address");
  const granted = new URL(grant.redirect_uri);
  const targetMatches = granted.origin === callbackRequest.origin && granted.pathname === callbackRequest.pathname;
  const parametersMatch = granted.searchParams.size === callbackRequest.searchParams.size &&
    ["code", "state", "iss"].every((name) => granted.searchParams.getAll(name).length === 1 &&
      granted.searchParams.get(name) === callbackRequest.searchParams.get(name));
  check(targetMatches && parametersMatch,
    `issuer grant mismatch (callback target matches ${targetMatches}, callback parameters match ${parametersMatch}, request matches response ${requestMatchesResponse})`);
  check(await callback.headerValue("location") === appPage.pathname, "the publisher did not return to the original page");

  step = "browser edge session and complete page";
  const cookieHeaders = await callback.headerValues("set-cookie");
  const edgeHeader = cookieHeaders.find((value) => value.startsWith(`${sessionCookie}=`));
  check(edgeHeader && !/;\s*domain=/i.test(edgeHeader), "the callback did not issue a host-only edge cookie");
  const [cookie] = (await context.cookies([published.origin])).filter((value) => value.name === sessionCookie);
  check(cookie && cookie.secure && cookie.httpOnly && cookie.sameSite === "Lax" &&
    cookie.path === "/" && cookie.domain === published.hostname, "Chromium did not retain the secure edge cookie");
  check((await context.cookies([issuer.origin])).every((value) => value.name !== sessionCookie), "the edge cookie appeared on the issuer origin");
  check(await page.evaluate((name) => !document.cookie.split(";").some((pair) => pair.trim().startsWith(`${name}=`)), sessionCookie),
    "the edge cookie was visible to document JavaScript");
  const bytes = await download.body();
  check(bytes.byteLength === config.pageBytes && createHash("sha256").update(bytes).digest("hex") === config.pageHash,
    "Chromium did not receive the complete page");
  const security = await download.securityDetails();
  check(security?.protocol?.startsWith("TLS"), "the browser did not report a verified HTTPS transfer");

  step = "same-origin browser WebSocket";
  const message = await page.evaluate(({ address, words }) => new Promise((resolve, reject) => {
    const socket = new WebSocket(address);
    const timer = setTimeout(() => {
      socket.close();
      reject(new Error("WebSocket timed out"));
    }, 10_000);
    socket.addEventListener("open", () => socket.send(words), { once: true });
    socket.addEventListener("message", (event) => {
      clearTimeout(timer);
      socket.close();
      resolve(event.data);
    }, { once: true });
    socket.addEventListener("error", () => {
      clearTimeout(timer);
      reject(new Error("WebSocket failed"));
    }, { once: true });
  }), { address: websocket.href, words: config.words });
  check(message === config.answer, "Chromium did not receive the app's answer on the WebSocket");
  check(pageErrors.length === 0, "the authorize journey raised a browser script error");
  console.log(`Chromium ${browser.version()} signed in through the password dialog and completed the shipped authorization UI, edge cookie, ${bytes.byteLength}-byte page, and WebSocket.`);
} catch (error) {
  // Browser exceptions can include OAuth callback URLs. Only report fixed
  // assertion messages or exception types, with no credential or URL values.
  const detail = error instanceof JourneyFailure ? error.message : error.name;
  console.error(`WEB1 Chromium failed at ${step}: ${detail}`);
  if (observed.length) console.error(`Observed ${observed.join(", ")}`);
  process.exitCode = 1;
} finally {
  if (browser) await browser.close();
}
