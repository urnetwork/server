// Node's platform fixture for the staged key-origin frame and Worker. Go
// sends the page operations and verifies the replies. The only network
// connections allowed here are the two fixture listeners on loopback.
import {createInterface} from "node:readline";
import {get} from "node:http";
import {join} from "node:path";
import {Readable} from "node:stream";
import {pathToFileURL} from "node:url";

const node = process;
const [originFiles, indexedDbPath, siteAddress, memberAddress, pageClientPath] = node.argv.slice(2);
const loopback = (address) => {
  const url = new URL(address);
  if (url.protocol !== "http:" || url.hostname !== "127.0.0.1" || !url.port || url.origin !== address) {
    throw new Error("expected a loopback fixture listener");
  }
  return url.origin;
};
const site = loopback(siteAddress);
const member = loopback(memberAddress);
const nativeFetch = globalThis.fetch;
const {installFakeIndexedDb} = await import(pathToFileURL(indexedDbPath));
installFakeIndexedDb(globalThis);
const {SidecarFrame, stagedConfig} = await import(pathToFileURL(join(originFiles, "loader.js")));
const {serveWorker} = await import(pathToFileURL(join(originFiles, "worker.js")));
const pageClient = pageClientPath ? await import(pathToFileURL(pageClientPath)) : null;
const pageOrigin = stagedConfig.origins[0];
const keyOrigin = pageOrigin.replace("//ur.", "//sidecar.");
const serviceOrigins = new Map(Object.entries(stagedConfig.urls).map(([name, origin]) => [origin, name]));
const authRoutes = [];

// Go's browser transport selects Fetch when its host identifies as a Worker.
globalThis.process = Object.create(node, {argv0: {value: "wasm-page-worker"}});
console.log = (...words) => console.error(...words);
globalThis.fetch = async (address, options) => {
  const url = new URL(address, keyOrigin + "/v1/");
  if (url.origin === keyOrigin && url.pathname === "/v1/sidecar.wasm" && !url.search) {
    return new Promise((resolve, reject) => {
      get(site + url.pathname, {headers: {Host: url.host}}, (response) => {
        resolve(new Response(Readable.toWeb(response), {status: response.statusCode, headers: response.headers}));
      }).once("error", reject);
    });
  }
  const service = serviceOrigins.get(url.origin);
  if (!["api", "auth", "evs", "gkm"].includes(service)) {
    throw new Error("service outside the page fixture");
  }
  const response = await nativeFetch(member + "/service/" + service + url.pathname + url.search, {...options, redirect: "error"});
  if (pageClient && service === "api" && ["/auth/code-login", "/network/auth-client"].includes(url.pathname)) {
    authRoutes.push({method: options?.method ?? "GET", path: url.pathname, status: response.status});
  }
  return response;
};

// Two simulated documents share the browser's exclusive lock. Once a holder
// starts, this scenario keeps it alive until both documents observe sign-out.
const held = new Set();
const locks = {request(name, options, callback) {
  if (held.has(name)) {
    return options.ifAvailable ? Promise.resolve(callback(null)) : new Promise(() => {});
  }
  held.add(name);
  return Promise.resolve(callback({name, mode: "exclusive"}));
}};

let workers = 0;
let starts = 0;
const tabs = new Map();
function createTab(corrupt) {
  const parent = {};
  const frame = new SidecarFrame({
    window: {parent},
    navigator: {locks, storage: {persist: async () => true}},
    subtle: crypto.subtle,
    fetch: async (address, options) => {
      const reply = await globalThis.fetch(address, options);
      if (!corrupt || address !== "sidecar.wasm") return reply;
      const bytes = new Uint8Array(await reply.arrayBuffer());
      bytes[bytes.length - 1] ^= 1;
      return new Response(bytes, {status: reply.status});
    },
    createWorker() {
      workers++;
      const fromFrame = [];
      const fromWorker = [];
      const scope = {
        navigator: {locks}, BroadcastChannel, crypto,
        get Go() { starts++; return globalThis.Go; },
        get urnetworkSidecar() { return globalThis.urnetworkSidecar; },
        addEventListener(kind, listener) { if (kind === "message") fromFrame.push(listener); },
        postMessage(data) { queueMicrotask(() => fromWorker.forEach((listener) => listener({data}))); },
      };
      serveWorker(scope);
      if (workers === 1) globalThis.urnetworkSidecarMint = scope.urnetworkSidecarMint;
      return {
        addEventListener(kind, listener) { if (kind === "message") fromWorker.push(listener); },
        postMessage(data) { queueMicrotask(() => fromFrame.forEach((listener) => listener({data}))); },
        terminate() {},
      };
    },
  }, stagedConfig);
  if (pageClient) return connectPageClient(frame, parent);

  const pending = new Map();
  parent.postMessage = (message, targetOrigin) => {
    const done = pending.get(message.id);
    if (done) {
      pending.delete(message.id);
      done({message, targetOrigin});
    }
  };
  return (message) => new Promise((resolve) => {
    pending.set(message.id, resolve);
    frame.receive({data: {urnetwork_sidecar: 1, ...message}, origin: pageOrigin, source: parent});
  });
}

// Minimal document and postMessage plumbing for the production SidecarClient.
// Only Go chooses operations and asserts outcomes. No page renderer runs.
function connectPageClient(frame, parent) {
  let reply, targetOrigin, requestTarget, mounted;
  const listeners = new Map();
  parent.addEventListener = (type, listener) => listeners.set(type, listener);
  parent.removeEventListener = (type) => listeners.delete(type);
  const contentWindow = {postMessage(data, target) {
    requestTarget = target;
    if (target !== keyOrigin) throw new Error("wrong target origin for the fixture frame");
    queueMicrotask(() => frame.receive({data, origin: pageOrigin, source: parent}));
  }};
  parent.postMessage = (data, target) => {
    reply = data;
    targetOrigin = target;
    if (target !== pageOrigin) throw new Error("wrong target origin for the fixture page");
    queueMicrotask(() => listeners.get("message")?.({data, origin: keyOrigin, source: contentWindow}));
  };
  const attributes = new Map();
  const frameEvents = new Map();
  const iframe = {
    contentWindow,
    setAttribute: (name, value) => attributes.set(name, value),
    addEventListener: (type, listener) => frameEvents.set(type, listener),
    remove() { mounted = null; },
  };
  const document = {
    createElement(tag) {
      if (tag !== "iframe") throw new Error("unsupported fixture element");
      return iframe;
    },
    body: {appendChild(element) {
      mounted = element;
      queueMicrotask(() => frameEvents.get("load")?.());
    }},
  };
  let client;
  return async (request) => {
    reply = undefined;
    let message;
    switch (request.op) {
      case "hello":
        client = new pageClient.SidecarClient({document, window: parent, keyOrigin, networkId: request.network_id});
        try {
          message = {ok: true, hello: await client.open()};
        } catch (error) {
          if (!(error instanceof pageClient.SidecarClientError)) throw error;
          message = {ok: false, code: error.code};
        }
        break;
      case "enroll": message = await client.enroll(request.code); break;
      case "admission_status": message = await client.admissionStatus(); break;
      case "record_view": message = await client.recordView({logId: request.log_id}); break;
      case "sign_out": message = await client.signOut(); break;
      default: throw new Error("unsupported fixture operation");
    }
    return {message, wireMessage: reply, targetOrigin, frame: {
      src: mounted?.src, hidden: mounted?.hidden, requestTarget, referrerPolicy: attributes.get("referrerpolicy"),
    }};
  };
}

for await (const line of createInterface({input: node.stdin})) {
  const input = JSON.parse(line);
  if (input.close) break;
  let result;
  if (input.routes) {
    result = {authRoutes};
  } else if (input.storage) {
    const databases = Array.from(fakeIndexedDb.databases.keys());
    const root = fakeIndexedDb.raw("urnetwork-sidecar-v1-" + input.storage, "keys", "root");
    result = {databases, opaque: root instanceof CryptoKey && !root.extractable};
  } else {
    if (!tabs.has(input.tab)) tabs.set(input.tab, createTab(input.corrupt === true));
    result = await tabs.get(input.tab)(input.message);
  }
  await new Promise((resolve) => node.stdout.write(JSON.stringify({...result, starts, workers}) + "\n", resolve));
}
node.exit(0);
