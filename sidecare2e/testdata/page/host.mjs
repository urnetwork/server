// A browser for ur.io's page under Node (INTEGRATION.md's stack (Node)): one profile with its tabs, each a document at
// the page's origin that runs the page's own client (sidecar-client.js), the key origin's frame (the staged loader.js)
// and its Worker (the staged worker.js and sidecar.wasm, worker.mjs). Go is the person: it sends what they do and reads
// what the page shows.
//
//   node --liftoff-only host.mjs <the settings as JSON>
//
// Settings: page_origin, key_origin, address (where the key origin is served), client (sidecar-client.js), files (the folder
// of ur.io's fileText.js and snapshot.js), indexed_db (sdk/js's stand-in), work (a folder of the test's, whose files/ is the key origin's
// private file system). NODE_EXTRA_CA_CERTS and the proxy variables say how it reaches the services. Each line of stdin
// is one request with an id; each line of stdout answers one by its id, or tells an event, a refusal of the page's
// policy, a console line, a message that crossed between the page and the key origin, or, where settings hold test, a
// call of the page's local model, which a line of stdin with no id answers. What the person has to say yes to is asked in
// the key origin's own sheets, which the frame draws over the page and the person presses on there (frame_dom.mjs).
import {createHash, generateKeyPairSync, randomBytes, sign} from "node:crypto";
import {mkdirSync, rmSync, writeFileSync} from "node:fs";
import {createInterface} from "node:readline";
import {join} from "node:path";
import {pathToFileURL} from "node:url";
import {Worker} from "node:worker_threads";
import {browserFetch} from "./browser.mjs";
import {DirectoryHandle, pick} from "./files.mjs";
import {FrameWindow} from "./frame_dom.mjs";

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
const loader = await import(pathToFileURL(join(settings.work, "loader.mjs")));
const {SidecarFrame, stagedConfig} = loader;
// the key origin's own sheets, by the names that its document gives them to the frame
const sheets = {
  openSheet: loader.openWordsSheet, openEntrySheet: loader.openEntrySheet, openPrivateSheet: loader.openPrivateSheet, openCodeSheet: loader.openCodeSheet,
  openCodeEntrySheet: loader.openCodeEntrySheet, openCalendarSheet: loader.openCalendarSheet, openLinkSheet: loader.openLinkSheet,
  openMadeLinkSheet: loader.openMadeLinkSheet, openGuardedSheet: loader.openGuardedSheet,
};
const {MemberSidecarClient, SidecarClientError} = await import(pathToFileURL(settings.client));
const {Typing} = await import(pathToFileURL(join(settings.files, "fileText.js")));
const {applySnapshot} = await import(pathToFileURL(join(settings.files, "snapshot.js")));
const connect = Object.values(stagedConfig.urls);

// The page's own stored sign-in, its network token, which each tab of ur.io reads. It comes with every request, "" for nobody.
let signedIn = "";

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

// The computer's own passkeys, which the person touches for each prompt (WebAuthn, ES256 with user verification), or whose
// next prompt they dismiss. The key origin asks for them in its frame, which may ask for one that is there and make none, or
// in a window of its own.
const passkeys = new Map();
let touches = 0;
let dismisses = false;
const prompted = () => {
  if (dismisses) {
    dismisses = false;
    throw new DOMException("the person dismissed the prompt", "NotAllowedError");
  }
  touches += 1;
};
const buffer = (bytes) => bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength);
const sha256 = (bytes) => createHash("sha256").update(bytes).digest();
class PublicKeyCredential {
  constructor(id, response) { Object.assign(this, {type: "public-key", rawId: buffer(id), response}); }
}
const credentials = (isFramed) => ({
  async create({publicKey}) {
    if (isFramed) throw new DOMException("the page's policy lets the frame make no passkey", "NotAllowedError");
    prompted();
    const pair = generateKeyPairSync("ec", {namedCurve: "P-256"});
    const id = randomBytes(32);
    passkeys.set(id.toString("hex"), {key: pair.privateKey, rpId: publicKey.rp.id, count: 0});
    return new PublicKeyCredential(id, {
      clientDataJSON: buffer(clientData("webauthn.create", publicKey.challenge, isFramed)),
      getPublicKey: () => buffer(pair.publicKey.export({type: "spki", format: "der"})),
    });
  },
  async get({publicKey}) {
    const id = Buffer.from(publicKey.allowCredentials[0].id);
    const held = passkeys.get(id.toString("hex"));
    if (held === undefined || held.rpId !== publicKey.rpId) throw new DOMException("no such passkey here", "NotAllowedError");
    prompted();
    held.count += 1;
    const counter = Buffer.alloc(4);
    counter.writeUInt32BE(held.count);
    const authenticatorData = Buffer.concat([sha256(held.rpId), Buffer.from([0x05]), counter]);
    const data = clientData("webauthn.get", publicKey.challenge, isFramed);
    return new PublicKeyCredential(id, {
      clientDataJSON: buffer(data), authenticatorData: buffer(authenticatorData),
      signature: buffer(sign("sha256", Buffer.concat([authenticatorData, sha256(data)]), held.key)),
    });
  },
});
const clientData = (type, challenge, isFramed) => Buffer.from(JSON.stringify({type, challenge: Buffer.from(challenge).toString("base64url"), origin: settings.key_origin,
  crossOrigin: isFramed, ...(isFramed && {topOrigin: settings.page_origin})}));

// An element of the page's document, as far as the page's client uses it: the frame, and the dialog that the client lays it
// over the page in.
class PageElement {
  constructor(kind) { Object.assign(this, {kind, children: [], style: {}, attributes: {}, listeners: new Map(), hidden: false, inert: false, open: false}); }
  appendChild(child) { this.children.push(child); }
  setAttribute(name, value) { this.attributes[name] = value; }
  removeAttribute(name) {
    delete this.attributes[name];
    if (name === "style") this.style = {};
  }
  addEventListener(kind, listener) { this.listeners.set(kind, [...(this.listeners.get(kind) ?? []), listener]); }
  removeEventListener(kind, listener) { this.listeners.set(kind, (this.listeners.get(kind) ?? []).filter((other) => other !== listener)); }
  fire(kind) { for (const listener of this.listeners.get(kind) ?? []) listener({}); }
  focus() {}
  showModal() { this.open = true; }
  close() {
    this.open = false;
    queueMicrotask(() => this.fire("close"));
  }
  // itself or what it holds
  find(kind) { return this.kind === kind ? this : this.children.map((child) => child.find(kind)).find(Boolean); }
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

// ur.io's file screen on a tab (mmm's areas/bot/files), over the page's own client. The Worker's controller fileEditor has the file,
// its history and its drafts, and the page has what a snapshot says, by its own applySnapshot and Typing. The person's acts are
// its methods, each over once the controller rests. A copy that the controller made meanwhile is shared or downloaded as
// useFileText.js does it: a download starts once the controller says that the record has it.
class FileScreen {
  constructor(tab) {
    Object.assign(this, {tab, id: "", snapshot: null, given: "", download: null, late: null, wake: null});
    tab.client.watchViews(({id, from, snapshot, ended}) => {
      if (id !== this.id) return;
      // null where one was missed, which rest reads
      if (this.snapshot !== null) this.snapshot = ended ? null : applySnapshot(this.snapshot, snapshot, from);
      this.wake?.();
    });
  }

  async ask(op, fields) {
    const reply = await this.tab.client.request(op, fields);
    if (reply.ok !== true) throw Object.assign(new Error(`${op} ${fields.action ?? ""}: ${reply.code}`), {code: reply.code});
    return reply;
  }

  async act(action, args) {
    await this.ask("view_act", {view: this.id, controller: "fileEditor", action, args});
    return {ok: true};
  }

  // Reads what the act that was taken left, and again at each change until nothing is under way.
  async rest() {
    this.snapshot = null;
    for (;;) {
      if (this.snapshot === null) this.snapshot = applySnapshot(null, (await this.ask("view_read", {view: this.id})).view.snapshot);
      const {view, copy} = this.snapshot;
      if (copy && copy.file !== this.given) {
        this.given = copy.file;
        const kind = await this.give(copy, view);
        // the page says that the file is ready, and waits for one more tap
        if (kind === "late") return;
        await this.act("copied", {file: copy.file, kind});
        this.snapshot = null;
      } else if (copy?.recorded && this.download?.file === copy.file) {
        const {file, name, blob} = this.download;
        this.download = null;
        await this.tab.outlet.keep("download", name, blob);
        await this.act("copied", {file, kind: "started"});
        this.snapshot = null;
      } else if (view.closed || !(view.busy || view.reading)) {
        if (view.file) this.typing.take({text_revision: view.text_revision, text: this.snapshot.text ?? ""});
        return;
      } else {
        await new Promise((resolve) => { this.wake = resolve; });
        this.wake = null;
      }
    }
  }

  // What becomes of a copy: share, download, "" for neither, or late where the browser wants another tap for its sheet.
  async give({file, name, share}, view) {
    const {ok, blob} = await this.tab.client.takeFile({file});
    if (!ok) return "";
    const {outlet} = this.tab;
    const files = [new File([blob], name, {type: view.document?.media_type || (view.file ? "text/plain" : "application/octet-stream")})];
    const navigator = outlet.navigator();
    if (share && navigator.canShare?.({files})) {
      try {
        await navigator.share({files});
        return "share";
      } catch (error) {
        if (error.name === "AbortError") return "";
        if (error.name === "NotAllowedError") {
          this.late = {file, files};
          return "late";
        }
      }
    }
    this.download = {file, name, blob};
    return "download";
  }

  // A screen opens a controller of its own, which ends with it.
  async leave() {
    const {id} = this;
    this.id = "";
    this.late = null;
    if (id) await this.ask("view_close", {view: id});
  }

  // exact: words are a file's address, as of a card or a run's link
  async show(words, agent = "", exact = false) {
    await this.leave();
    this.id = (await this.ask("view_open", {controller: "fileEditor", args: {}})).view.id;
    this.typing = new Typing((action, args) => this.act(action, args));
    await this.act("show", {words, agent, exact});
    await this.rest();
  }

  async choose(path, draft = "") {
    await this.act("choose", {path, draft_id: draft});
    await this.rest();
  }

  // The tap on Search more, which the screen has while the controller takes it.
  async searchMore() {
    const {away_count: away, can_search_more: can} = this.snapshot.view;
    if (!(away > 0 && can)) throw new Error(`the screen has no Search more to tap: ${away} repos away`);
    await this.act("searchMore", {});
    await this.rest();
  }

  // Every file's name, as a person sees them who clears the words.
  async showAll() {
    await this.act("search", {words: "", names_only: true});
    await this.rest();
  }

  async edit(text, cursor) {
    this.typing.type(text, cursor);
    await this.typing.flush();
    await this.rest();
  }

  async save(choice = "") {
    await this.act("save", {choice});
    await this.rest();
  }

  async back(discard = false) {
    await this.act("back", {discard});
    await this.rest();
  }

  async export(share) {
    await this.act("export", {share});
    await this.rest();
  }

  // The tap that a file waits for which was read too late for the first one.
  async finishShare() {
    const {file, files} = this.late;
    this.late = null;
    await this.tab.outlet.navigator().share({files});
    await this.act("copied", {file, kind: "share"});
    await this.rest();
  }

  async handOver(path, share) {
    await this.act("handOver", {path, share});
    await this.rest();
  }

  shown() {
    const {view = {}, copy = null} = this.snapshot ?? {};
    return {...view, text: view.file ? this.typing.text : "", handoff: copy !== null};
  }
}

async function fileScreen(tab, {method, args = [], sheet}) {
  if (sheet !== undefined) tab.outlet.sheet = sheet;
  tab.files ??= new FileScreen(tab);
  if (method) await tab.files[method](...args);
  return {view: tab.files.shown(), kept: tab.outlet.kept.splice(0)};
}

// What an agent asks the person to type in private, as ur.io's page has it (mmm's shell/PrivateInput.jsx): the sdk's humanInput
// controller says that something is asked, and for each request the page has the key origin's own sheet laid over it until it
// was answered there. While the tab is behind another it lays none. A tab whose Worker only relays to another tab's gets no
// view (worker.js: a view belongs to the tab that opened it, at the Worker that holds the network), so it has nothing to lay.
class PrivateInputScreen {
  constructor(tab, language) {
    Object.assign(this, {tab, language, id: "", snapshot: null, refused: "", asked: "", outcomes: []});
    tab.client.watchViews(({id, from, snapshot, ended}) => {
      if (id !== this.id) return;
      this.snapshot = ended ? null : applySnapshot(this.snapshot, snapshot, from);
      if (this.snapshot === null && !ended) this.read();
      else this.changed();
    });
  }

  async open() {
    const reply = await this.tab.client.request("view_open", {controller: "humanInput", args: {}});
    if (reply.code === "unavailable") {
      this.refused = reply.code;
      return;
    }
    if (reply.ok !== true) throw new Error("the private input's view: " + reply.code);
    this.id = reply.view.id;
    await this.read();
  }

  async read() {
    const reply = await this.tab.client.request("view_read", {view: this.id});
    if (reply.ok !== true) throw new Error("the private input's view: " + reply.code);
    this.snapshot = applySnapshot(null, reply.view.snapshot);
    this.changed();
  }

  changed() {
    const {request_id: request = "", request_version: version = 0} = this.snapshot ?? {};
    const asked = request && `${request} ${version}`;
    if (asked === this.asked) return;
    this.asked = asked;
    if (asked) this.lay(asked);
  }

  async lay(asked) {
    while (this.asked === asked) {
      if (this.tab.window.document.visibilityState === "visible") {
        const {ok, sheet} = await this.tab.client.enterPrivate({view: this.id, language: this.language, theme: "dark"});
        if (ok === true) {
          this.outcomes.push(sheet.outcome);
          if (sheet.outcome === "sent" || sheet.outcome === "declined") return;
        }
      }
      // a sheet that ended without an answer comes back, and so does one that couldn't be laid while another was there
      await new Promise((resolve) => { setTimeout(resolve, 500); });
    }
  }
}

// One open tab.
class Tab {
  constructor(name, networkId) {
    this.name = name;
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
      const navigator = {locks: {}, storage: {persist: async () => !storageBlocked}, sendBeacon};
      this.frame = new FrameWindow({
        parent: this.window, navigator, credentials, ...on(frameListeners), isShown: () => !element.hidden,
        allows: (feature) => (element.attributes.allow ?? "").split("; ").includes(`${feature} ${settings.key_origin}`),
      });
      const {document} = this.frame;
      frame = new SidecarFrame({
        window: this.frame, navigator, document, subtle: crypto.subtle,
        fetch: browserFetch({origin: settings.key_origin, address: settings.address, connect, refused}),
        createWorker: () => createWorker(this.threads),
        ...Object.fromEntries(Object.entries(sheets).map(([name, open]) => [name, (sheet) => open({document, ...sheet})])),
      }, stagedConfig);
      frame.start();
    };
    this.unmount = (crash = false) => {
      if (frame === null) return;
      if (!crash) fire(frameListeners, "pagehide", {});
      frameListeners.clear();
      this.frame.close();
      frame = null;
      for (const thread of this.threads) thread.terminate();
    };
    const body = new PageElement("body");
    body.appendChild = (element) => {
      body.children.push(element);
      const framing = element.find("iframe");
      mount(framing);
      queueMicrotask(() => framing.fire("load"));
    };
    this.window.document = {
      visibilityState: "visible", activeElement: null, addEventListener() {}, removeEventListener() {},
      createElement: (kind) => Object.assign(new PageElement(kind), {contentWindow: kind === "iframe" ? contentWindow : undefined, remove: () => this.unmount()}),
      body,
    };
    this.client = new MemberSidecarClient({window: this.window, document: this.window.document, keyOrigin: settings.key_origin, signIn: () => signedIn, networkId});
    this.client.watchHarness((event) => tell({event: {tab: name, value: event}}));
  }

  // The person goes to another tab, or comes back to this one.
  show(isVisible) {
    this.window.document.visibilityState = isVisible ? "visible" : "hidden";
    this.frame.document.show(isVisible);
  }

  // Has the page ask for something that the key origin asks the person about, who presses each of presses in its turn on the
  // sheets that come. The last is pressed again where a sheet asks for it again, until the page has its answer. The answer has
  // what stood there at each press and how often they touched their passkey.
  async pressing(ask, presses) {
    const shown = [];
    const before = touches;
    let isOver = false;
    const asked = ask().finally(() => { isOver = true; });
    // an answer that no press waits for any more is told once, below
    asked.catch(() => {});
    for (let index = 0; !isOver; index = Math.min(index + 1, presses.length - 1)) {
      const stood = await this.frame.press(presses[index], () => isOver);
      if (stood !== null) shown.push(stood);
    }
    return {...await asked, shown, touches: touches - before};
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
  if (input.sign_in !== undefined) signedIn = input.sign_in;
  if (input.open) {
    const tab = new Tab(input.tab, input.open);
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
  if (input.behind !== undefined) {
    tab.show(!input.behind);
    return {};
  }
  if (input.private_input) {
    // the page opens the view that says what an agent asks for, or the person answers the sheet that it had laid
    const {watch, dismiss, ...act} = input.private_input;
    if (watch) {
      tab.private = new PrivateInputScreen(tab, watch);
      await tab.private.open();
    }
    if (dismiss) dismisses = true;
    const front = await tab.frame.act(act);
    return {ok: true, private_input: tab.private.snapshot, refused: tab.private.refused, outcomes: tab.private.outcomes, front};
  }
  if (input.sheet) {
    // a sheet that something done on a screen brings, which no request of the page's waits for: the person presses on it, or looks
    const {press} = input.sheet;
    return {ok: true, shown: [press === undefined ? tab.frame.shown() : await tab.frame.press(press)]};
  }
  if (input.files) return fileScreen(tab, input.files);
  // of its Worker and of those that a program runs in alone
  if (input.memory) return {memory: (await Promise.all(Array.from(tab.threads, memoryOf))).reduce((sum, byteCount) => sum + byteCount, 0)};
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
  if (input.call) {
    const ask = () => tab.client[input.call](...(input.args ?? []));
    return input.presses ? tab.pressing(ask, input.presses) : ask();
  }
  if (input.foreign) {
    tab.foreign(input.foreign);
    return {};
  }
  tab.forged = input.forge;
  const ask = () => tab.client.request(input.op, input.fields ?? {});
  return input.presses ? tab.pressing(ask, input.presses) : ask();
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
