// A browser for ur.io's page under Node (INTEGRATION.md's stack (Node)): one profile with its tabs, each a document at
// the page's origin that runs the page's own client (sidecar-client.js), the key origin's frame (the staged loader.js)
// and its Worker (the staged worker.js and sidecar.wasm, worker.mjs). Go is the person: it sends what they do and reads
// what the page shows.
//
//   node --liftoff-only host.mjs <the settings as JSON>
//
// Settings: page_origin, key_origin, address (where the key origin is served), client (sidecar-client.js), files (ur.io's
// fileText.js, or none), indexed_db (sdk/js's stand-in), work (a folder of the test's, whose files/ is the key origin's
// private file system). NODE_EXTRA_CA_CERTS and the proxy variables say how it reaches the services. Each line of stdin
// is one request with an id; each line of stdout answers one by its id, or tells an event, a refusal of the page's
// policy, a console line, a message that crossed between the page and the key origin, or, where settings hold test, a
// call of the page's local model, which a line of stdin with no id answers.
//
// Every yes and every passkey is asked for in a sheet of the key origin's own, laid over the page (owner decision 1441): the
// person reads and presses it here (Sheet), and the page hears the outcome. With draws the frame has a document it can draw
// in, where the person answers its private input sheet (frame_dom.mjs).
import {createHash, generateKeyPairSync, randomBytes, sign} from "node:crypto";
import {mkdirSync, rmSync, writeFileSync} from "node:fs";
import {createInterface} from "node:readline";
import {join} from "node:path";
import {pathToFileURL} from "node:url";
import {Worker} from "node:worker_threads";
import {browserFetch} from "./browser.mjs";
import {DirectoryHandle, pick} from "./files.mjs";
import {FrameDocument} from "./frame_dom.mjs";

const settings = JSON.parse(process.argv[2]);
const tell = (line) => process.stdout.write(JSON.stringify(line) + "\n");
const refused = (what) => tell({refused: what});
for (const level of ["log", "info", "warn", "error", "debug"]) console[level] = (...words) => tell({console: words.map(String).join(" ")});
process.on("uncaughtException", (error) => tell({console: "uncaught: " + (error?.stack ?? error)}));
process.on("unhandledRejection", (error) => tell({console: "unhandled: " + (error?.stack ?? error)}));

// The key origin's scripts as it serves them, so what runs is what a browser gets.
const files = {};
for (const name of ["", "loader.js", "worker.js"]) {
  const reply = await browserFetch({origin: settings.key_origin, address: settings.address, connect: [], refused})(name);
  if (reply.status !== 200) throw new Error(`the key origin answers /v1/${name} with ${reply.status}`);
  files[name] = await reply.text();
  if (name) writeFileSync(join(settings.work, name.replace(".js", ".mjs")), files[name]);
}
const {SidecarFrame, openPrivateSheet, stagedConfig} = await import(pathToFileURL(join(settings.work, "loader.mjs")));
const {MemberSidecarClient, SidecarClientError} = await import(pathToFileURL(settings.client));
const {Typing} = settings.files ? await import(pathToFileURL(settings.files)) : {};
const connect = Object.values(stagedConfig.urls);

// The profile: the key origin's databases by name, each {version, stores: name -> key -> value}, its locks, and whether
// the person's setting refuses the key origin its storage.
const databases = new Map();
let storageBlocked = false;
const privateFiles = join(settings.work, "files");
const locks = new Map();
let lockCount = 0;
function nextHolder(name) {
  const queue = locks.get(name);
  if (queue.length !== 0 && !queue[0].granted) {
    queue[0].granted = true;
    queue[0].grant();
  }
}
function releaseLocks(chosen) {
  for (const [name, queue] of locks) {
    locks.set(name, queue.filter((entry) => !chosen(entry)));
    nextHolder(name);
  }
}

// What a Worker asks of its browser.
function serveBrowser(thread, message) {
  const answer = (fields) => thread.postMessage({host: "answer", id: message.id, ...fields});
  switch (message.host) {
    case "lock": {
      if (!locks.has(message.name)) locks.set(message.name, []);
      const queue = locks.get(message.name);
      if (message.ifAvailable && queue.length !== 0) return answer({granted: false});
      const id = ++lockCount;
      queue.push({id, thread, granted: false, grant: () => answer({granted: true, lock: id})});
      return nextHolder(message.name);
    }
    case "unlock": return releaseLocks((entry) => entry.id === message.lock);
    case "read": return answer({...databases.get(message.database)});
    case "stores": {
      const kept = databases.get(message.database) ?? {stores: new Map()};
      kept.version = message.version;
      for (const store of message.stores) if (!kept.stores.has(store)) kept.stores.set(store, new Map());
      return databases.set(message.database, kept);
    }
    case "commit":
      for (const {database, store, key, value} of message.changes) {
        const records = databases.get(database).stores.get(store);
        if (value === undefined) records.delete(key);
        else records.set(key, value);
      }
      return undefined;
    case "refused": return refused(message.what);
    case "console": return tell({console: message.text});
  }
}

// Every Worker by its number, for the answers to its local model's calls.
const workers = new Map();
let workerCount = 0;
// Who waits to hear a Worker's memory.
const memoryAsked = new Map();
let memoryCount = 0;
const memoryOf = (thread) => new Promise((resolve) => {
  memoryAsked.set(++memoryCount, resolve);
  thread.postMessage({host: "memory", id: memoryCount});
});

// The frame's Worker. Its messages wait until the thread runs, as a browser queues them.
function createWorker(threads) {
  const listeners = [];
  const queued = [];
  let ready = false;
  const thread = new Worker(new URL("worker.mjs", import.meta.url), {workerData: {
    keyOrigin: settings.key_origin, address: settings.address, connect, storageBlocked, files: privateFiles,
    workerScript: pathToFileURL(join(settings.work, "worker.mjs")).href, indexedDbScript: pathToFileURL(settings.indexed_db).href,
    test: settings.test,
  }});
  threads.add(thread);
  const number = ++workerCount;
  workers.set(number, thread);
  thread.on("message", (message) => {
    if (message.host === "message") return listeners.forEach((listener) => listener({data: message.data}));
    if (message.host === "memory") {
      memoryAsked.get(message.id)(message.byteCount);
      return memoryAsked.delete(message.id);
    }
    if (message.host === "model") return tell({model: {worker: number, call: message.call, request: message.request, left: message.left === true}});
    if (message.host !== "ready") return serveBrowser(thread, message);
    ready = true;
    for (const [data, transfer] of queued.splice(0)) thread.postMessage({host: "message", data}, transfer);
  });
  thread.on("error", (error) => tell({console: "worker: " + (error?.stack ?? error)}));
  thread.on("exit", () => {
    threads.delete(thread);
    workers.delete(number);
    if (settings.test) tell({model: {worker: number, gone: true}});
    releaseLocks((entry) => entry.thread === thread);
  });
  return {
    addEventListener(kind, listener) { if (kind === "message") listeners.push(listener); },
    postMessage(data, transfer) {
      if (ready) thread.postMessage({host: "message", data}, transfer);
      else queued.push([data, transfer]);
    },
    terminate() { thread.terminate(); },
  };
}

// The computer's own passkey, which the person touches for each ceremony that a sheet of the key origin's asks the browser
// for (WebAuthn, ES256 with user verification). The browser writes down the origin of the document that asked, and that no
// page was above it, as in the window of its own that the key origin opens in Firefox and Safari. The answer is what
// loader.js reads of the browser's.
const presenceRpId = "ur.io";
const passkeys = new Map();
const sha256 = (bytes) => createHash("sha256").update(bytes).digest();
const clientData = (type, challenge) => Buffer.from(JSON.stringify(
  {type, challenge: Buffer.from(challenge, "base64").toString("base64url"), origin: settings.key_origin, crossOrigin: false}));
function touch({operation, challenge, credential_id}) {
  if (operation === "create") {
    const pair = generateKeyPairSync("ec", {namedCurve: "P-256"});
    const id = randomBytes(32).toString("base64");
    passkeys.set(id, {key: pair.privateKey, count: 0});
    return {
      credential_id: id, public_key_spki: pair.publicKey.export({type: "spki", format: "der"}).toString("base64"),
      client_data_json: clientData("webauthn.create", challenge).toString("base64"),
    };
  }
  const held = passkeys.get(credential_id);
  if (held === undefined) throw new Error("the browser holds no such passkey: " + credential_id);
  held.count += 1;
  const counter = Buffer.alloc(4);
  counter.writeUInt32BE(held.count);
  const authenticatorData = Buffer.concat([sha256(presenceRpId), Buffer.from([0x05]), counter]);
  const data = clientData("webauthn.get", challenge);
  return {
    credential_id, client_data_json: data.toString("base64"), authenticator_data: authenticatorData.toString("base64"),
    signature: sign("sha256", Buffer.concat([authenticatorData, sha256(data)]), held.key).toString("base64"),
  };
}

// A sheet of the key origin's over the page (loader.js's openGuardedSheet), as the person in front of it has it: what it is
// for, with all that it says it from, and its buttons. mmm's own tests draw each sheet in real browsers.
class Sheet {
  constructor({name = "confirm", args, snapshot, act, asks, ended}) {
    Object.assign(this, {name, args, snapshot, act, asks, ended, outcome: "", touches: 0});
  }

  end(outcome) {
    if (this.outcome !== "") return;
    this.outcome = outcome;
    this.ended(outcome);
  }

  // The person's press on its main button, or the button of the sheet about a store (storeSheet). For each ceremony that
  // waits then the browser asks for the passkey, and the person touches it (presenceSteps).
  async press(button) {
    if (this.outcome !== "") throw new Error("nobody presses on a sheet that is gone");
    if (this.name === "store") {
      if (await this.act(button) === null) throw new Error("the sheet about the store takes no " + button);
      return this.end(button);
    }
    if (this.asks === undefined) throw new Error("no such button on the sheet " + this.name + ": " + button);
    let reply = await this.asks.first();
    while (reply.ok === true && reply.presence_step?.ceremony) {
      const {session_id, ceremony} = reply.presence_step;
      const answer = ceremony.operation === "press" ? {pressed: true} : touch(ceremony);
      if (ceremony.operation !== "press") this.touches += 1;
      reply = await this.asks.ask({op: "presence_answer", presence_session_id: session_id, ...answer});
    }
    return this.end(reply.ok !== true ? "refused" : this.name === "passkey" ? "added" : "confirmed");
  }

  get said() {
    const {name, args, snapshot, outcome, touches} = this;
    return {name, args, snapshot, outcome, touches};
  }
}

// A beacon outlives the document that sent it, which reads no answer to it and so needs none to allow its origin.
function sendBeacon(url, body) {
  const unsent = (what) => what.startsWith("cors ") || refused(what);
  browserFetch({origin: settings.key_origin, address: settings.address, connect, refused: unsent})(url, {method: "POST", body})
    .then((response) => tell({console: "beacon " + url + " " + response.status}), (error) => tell({console: "beacon " + url + ": " + error}));
  return true;
}

// What the browser does with a file its page shares or downloads. sheet says what the person does with the share sheet:
// share, cancel, late for a tap that no longer counts, once, or empty for a browser with none.
class FileOutlet {
  constructor() { Object.assign(this, {sheet: "", kept: []}); }

  async keep(how, name, blob) {
    this.kept.push({how, name, type: blob.type, content: Buffer.from(await blob.arrayBuffer()).toString("base64")});
  }

  navigator() {
    if (this.sheet === "") return {};
    return {
      canShare: ({files}) => files.length === 1 && files[0] instanceof File,
      share: async ({files}) => {
        const {sheet} = this;
        if (sheet === "cancel") throw new DOMException("Share canceled", "AbortError");
        if (sheet === "late") {
          this.sheet = "share";
          throw new DOMException("Must be handling a user gesture", "NotAllowedError");
        }
        await this.keep("share", files[0].name, files[0]);
      },
    };
  }
}

// What the person does on ur.io's file screen, as the action of the sdk's controller that the screen asks for.
const fileActs = {
  show: (words, agent = "", exact = false) => ["show", {words, agent, exact}],
  searchMore: () => ["searchMore", {}],
  showAll: () => ["search", {words: "", names_only: true}],
  choose: (path, draft = "") => ["choose", {path, draft_id: draft}],
  save: (choice = "") => ["save", {choice}],
  export: (share) => ["export", {share}],
  handOver: (path, share) => ["handOver", {path, share}],
  back: (discard = false) => ["back", {discard}],
};

// ur.io's file screen on a tab (mmm's areas/bot/files): it draws the sdk's controller, which runs in the Worker. What the
// person types reaches it through the screen's own Typing, and a copy that it made goes where the browser lets it, as
// useFileText.js has it.
class FileScreen {
  constructor(tab) {
    this.tab = tab;
    this.given = "";
    this.typing = new Typing((action, args) => this.act(action, args).then(() => ({ok: true}), () => ({ok: false})));
  }

  async ask(op, fields) {
    const reply = await this.tab.client.request(op, fields);
    if (reply.ok !== true) throw new Error(`the file screen's ${op} ${fields.action ?? ""} answered ${reply.code}`);
    return reply.view;
  }

  act(action, args) { return this.ask("view_act", {view: this.id, controller: "fileEditor", action, args}); }

  async do(method, args) {
    this.id ??= (await this.ask("view_open", {controller: "fileEditor", args: {}})).id;
    if (method === "edit") this.typing.type(...args);
    await this.typing.flush();
    if (method && method !== "edit") await this.act(...fileActs[method](...args));
    return this.rest();
  }

  // What the screen shows once nothing is on its way.
  async rest() {
    for (;;) {
      const {view, text, copy} = (await this.ask("view_read", {view: this.id})).snapshot;
      if (view.file) this.typing.take({text_revision: view.text_revision, text});
      if (copy && copy.file !== this.given) {
        this.given = copy.file;
        await this.act("copied", {file: copy.file, kind: await this.give(copy)});
      } else if (!copy && !view.busy && !view.reading) return {...view, text};
      else await new Promise((resolve) => { setTimeout(resolve, 20); });
    }
  }

  async give({file, name, share}) {
    const {client, outlet} = this.tab;
    const reply = await client.takeFile({file});
    if (reply.ok !== true) return "failed";
    const browser = outlet.navigator();
    const files = [new File([reply.blob], name)];
    if (share && browser.canShare?.({files})) {
      try {
        await browser.share({files});
        return "share";
      } catch (error) {
        if (error.name === "AbortError") return "";
      }
    }
    await outlet.keep("download", name, reply.blob);
    return "download";
  }
}

async function fileScreen(tab, {method, args = [], sheet}) {
  if (sheet !== undefined) tab.outlet.sheet = sheet;
  tab.files ??= new FileScreen(tab);
  return {view: await tab.files.do(method, args), kept: tab.outlet.kept.splice(0)};
}

// An element that the page's client makes: the key origin's frame, and the layer over the page that it lies in (a dialog).
class PageElement {
  constructor(name, events) {
    Object.assign(this, {name, children: [], style: {}, hidden: false, inert: false, isOpen: false, ...events});
  }
  appendChild(child) { this.children.push(child); }
  setAttribute() {}
  removeAttribute(name) { if (name === "style") this.style = {}; }
  focus() {}
  remove() {}
  showModal() {
    if (this.isOpen) throw new DOMException("the dialog is open", "InvalidStateError");
    this.isOpen = true;
  }
  close() { this.isOpen = false; }
}

// One open tab, whose page is signed in as byJwt says.
class Tab {
  constructor(name, networkId, byJwt) {
    this.name = name;
    this.sheet = null;
    this.threads = new Set();
    const pageListeners = new Map();
    const frameListeners = new Map();
    const on = (listeners) => ({
      addEventListener: (kind, listener) => { listeners.set(kind, [...(listeners.get(kind) ?? []), listener]); },
      removeEventListener: (kind, listener) => { listeners.set(kind, (listeners.get(kind) ?? []).filter((other) => other !== listener)); },
    });
    const fire = (listeners, kind, event) => (listeners.get(kind) ?? []).forEach((listener) => listener(event));
    this.window = {
      isSecureContext: true, location: {origin: settings.page_origin}, AbortController, AbortSignal,
      navigator: {userActivation: {isActive: true}}, File, URL,
      setTimeout, clearTimeout, setInterval, clearInterval, ...on(pageListeners),
    };
    this.window.top = this.window;
    this.navigator = this.window.navigator;
    this.outlet = new FileOutlet();
    let frame = null;
    const contentWindow = {postMessage: (data, target, ports = []) => {
      if (target !== settings.key_origin) return;
      tell({wire: {tab: name, to: "key origin", data}});
      if (this.forged) {
        // another site's window, and one that holds the frame's own, answer first with the request's id
        const {origin, reply} = this.forged;
        this.forged = null;
        for (const source of [{}, contentWindow]) fire(pageListeners, "message", {data: {...reply, id: data.id}, origin, source});
      }
      const copy = structuredClone(data);
      queueMicrotask(() => fire(frameListeners, "message", {data: copy, ports, origin: settings.page_origin, source: this.window}));
    }};
    this.window.postMessage = (data, target) => {
      if (target !== settings.page_origin) return refused("message to " + target);
      tell({wire: {tab: name, to: "page", data}});
      const copy = structuredClone(data);
      queueMicrotask(() => fire(pageListeners, "message", {data: copy, origin: settings.key_origin, source: contentWindow}));
    };
    // A script of another site posts to the frame, from a window of its own and as the frame's parent.
    this.foreign = ({origin, request}) => {
      const source = {postMessage: (data) => tell({wire: {tab: name, to: "page", data}})};
      fire(frameListeners, "message", {data: structuredClone(request), origin, source});
      fire(frameListeners, "message", {data: structuredClone(request), origin, source: this.window});
      fire(frameListeners, "message", {data: structuredClone(request), origin: settings.page_origin, source});
    };
    const mount = (element) => {
      this.mounted = element.src;
      this.drawn = settings.draws ? new FrameDocument(this.window) : null;
      const frameDocument = this.drawn ?? {visibilityState: "visible", addEventListener() {}, removeEventListener() {}};
      frame = new SidecarFrame({
        window: {parent: this.window, ...on(frameListeners)},
        navigator: {locks: {}, storage: {persist: async () => !storageBlocked}, sendBeacon},
        document: frameDocument, subtle: crypto.subtle,
        fetch: browserFetch({origin: settings.key_origin, address: settings.address, connect, refused}),
        createWorker: () => createWorker(this.threads),
        openGuardedSheet: (asked) => {
          const sheet = this.sheet = new Sheet(asked);
          return {close: () => sheet.end("closed"), changed() {}, endPasskey() {}};
        },
        ...(this.drawn && {openPrivateSheet: (asked) => openPrivateSheet({document: this.drawn, ...asked})}),
      }, stagedConfig);
      frame.start();
    };
    this.unmount = (crash = false) => {
      if (frame === null) return;
      if (!crash) fire(frameListeners, "pagehide", {});
      frameListeners.clear();
      frame = null;
      for (const thread of this.threads) thread.terminate();
    };
    // a frame runs from when the layer that it lies in is on the page
    const body = new PageElement("body", on(new Map()));
    body.appendChild = (layer) => {
      body.children.push(layer);
      for (const frame of layer.children) {
        mount(frame);
        queueMicrotask(frame.loaded);
      }
    };
    this.window.document = {
      visibilityState: "visible", addEventListener() {}, removeEventListener() {}, body, activeElement: body,
      createElement: (element) => {
        const events = new Map();
        const made = new PageElement(element, on(events));
        if (element === "iframe") Object.assign(made, {contentWindow, remove: () => this.unmount(), loaded: () => fire(events, "load", {})});
        return made;
      },
    };
    this.client = new MemberSidecarClient({window: this.window, document: this.window.document, keyOrigin: settings.key_origin, networkId, signIn: () => byJwt});
    this.client.watchHarness((event) => tell({event: {tab: name, value: event}}));
  }

  // The tab is gone, with no word to anyone when it crashes.
  async close(crash) {
    this.unmount(crash);
    this.client.close();
    await Promise.all(Array.from(this.threads, (thread) => thread.terminate()));
  }
}

const tabs = new Map();
async function answer(input) {
  if (input.open) {
    const tab = new Tab(input.tab, input.open, input.by_jwt);
    tabs.set(input.tab, tab);
    // the quick burner, whose frame starts with the code and no hello
    if (input.burner) return {...await tab.client.openBurner(input.burner), frame: tab.mounted};
    try {
      return {ok: true, hello: await tab.client.open(), frame: tab.mounted};
    } catch (error) {
      if (error instanceof SidecarClientError) return {ok: false, code: error.code};
      throw error;
    }
  }
  if (input.storage) {
    return {databases: Array.from(databases, ([name, {stores}]) => ({name, stores: Array.from(stores, ([store, records]) => ({
      name: store, records: Array.from(records, ([key, value]) => ({key, kind: value instanceof CryptoKey ? "CryptoKey" : typeof value,
        ...(value instanceof CryptoKey ? {extractable: value.extractable} : {})})),
    }))}))};
  }
  if (input.release) {
    // the key origin's next release, which the Workers made from here on run
    settings.test.release = input.release;
    return {};
  }
  if (input.storage_setting) {
    storageBlocked = input.block;
    return {};
  }
  if (input.clear) {
    databases.clear();
    rmSync(privateFiles, {recursive: true, force: true});
    return {};
  }
  if (input.fetch) {
    // the page's own call to api, as its scripts make it
    const {url, ...options} = input.fetch;
    const response = await browserFetch({origin: settings.page_origin, address: settings.address, connect: [stagedConfig.urls.api], refused})(url, options);
    return {status: response.status, body: await response.text()};
  }
  const tab = tabs.get(input.tab);
  if (tab === undefined) throw new Error("no such tab: " + input.tab);
  if (input.close) {
    tabs.delete(input.tab);
    await tab.close(input.close === "crash");
    return {};
  }
  if (input.private_input) {
    // the person answers the frame's private input sheet, or looks at it. Its buttons answer nothing in its first second
    if (input.private_input.press !== undefined) await new Promise((resolve) => { setTimeout(resolve, 1200); });
    return {ok: true, shown: tab.drawn.act(input.private_input)};
  }
  if (input.sheet) {
    // the person reads the key origin's sheet over the page, presses on it or leaves it
    const {sheet} = tab;
    if (sheet === null || sheet.outcome !== "") return {ok: true, sheet: null};
    if (input.sheet.press !== undefined) await sheet.press(input.sheet.press);
    if (input.sheet.leave) sheet.end("closed");
    return {ok: true, sheet: sheet.said};
  }
  if (input.files) return fileScreen(tab, input.files);
  if (input.memory) return {memory: await Promise.all(Array.from(tab.threads, memoryOf))};
  if (input.export) {
    // the storage screen's Export: into the folder the person picks, or part by part, each saved there as they click it
    const folder = join(settings.work, input.export.into);
    mkdirSync(folder, {recursive: true});
    const progress = [];
    const args = input.export.parts
      ? {savePart: async ({name, file}) => writeFileSync(join(folder, name), Buffer.from(await file.arrayBuffer()))}
      : {folder: new DirectoryHandle(folder)};
    return {...await tab.client.storageExport({...args, onProgress: (told) => { progress.push(told); }}), told: progress.length};
  }
  if (input.import) return tab.client.storageImport(pick(join(settings.work, input.import.from), input.import.parts === true));
  if (input.call) return tab.client[input.call](...(input.args ?? []));
  if (input.foreign) {
    tab.foreign(input.foreign);
    return {};
  }
  tab.forged = input.forge;
  return tab.client.request(input.op, input.fields ?? {});
}

tell({ready: true, config: stagedConfig});
for await (const line of createInterface({input: process.stdin})) {
  const input = JSON.parse(line);
  if (input.end) break;
  if (input.model) {
    workers.get(input.model.worker)?.postMessage({host: "model", call: input.model.call, line: input.model.line});
    continue;
  }
  answer(input).then((reply) => tell({id: input.id, reply}), (error) => tell({id: input.id, error: String(error?.stack ?? error)}));
}
for (const tab of tabs.values()) await tab.close(false);
process.exit(0);
