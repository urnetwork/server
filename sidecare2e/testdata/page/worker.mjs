// One key-origin Worker of the page host (host.mjs), in a thread of its own: the staged worker.js and the page Worker's
// Go build, on a browser's locks, storage and network. The host keeps the locks and the storage, so a Worker that ends
// frees its locks and leaves what it committed.
import {parentPort, workerData} from "node:worker_threads";
import {browserFetch, browserWebSocket} from "./browser.mjs";
import {FileHandle, originStorage} from "./files.mjs";

const {keyOrigin, address, connect, storageBlocked, files, workerScript, indexedDbScript, test} = workerData;
const refused = (what) => parentPort.postMessage({host: "refused", what});
globalThis.fetch = browserFetch({origin: keyOrigin, address, connect, refused});
globalThis.WebSocket = browserWebSocket({origin: keyOrigin, connect, refused});
// A Worker's location is its script's, from whose origin the page's build fetches the compute policy.
Object.defineProperty(globalThis, "location", {value: {origin: keyOrigin, href: keyOrigin + "/v1/worker.js"}, configurable: true});
// Go takes a host named node for one with no Fetch.
globalThis.process = Object.create(process, {argv0: {value: "page-worker"}});
for (const level of ["log", "info", "warn", "error", "debug"]) {
  console[level] = (...words) => parentPort.postMessage({host: "console", text: words.map(String).join(" ")});
}

// Each Go program's linear memory, which never shrinks, so their sizes are the most the Worker ever took.
const linear = [];
for (const name of ["instantiate", "instantiateStreaming"]) {
  const start = WebAssembly[name];
  WebAssembly[name] = async (...args) => {
    const started = await start.apply(WebAssembly, args);
    linear.push((started.instance ?? started).exports.mem);
    return started;
  };
}

// Requests to the host, answered by id.
let asked = 0;
const waiting = new Map();
const ask = (host, fields) => new Promise((resolve) => {
  asked += 1;
  waiting.set(asked, resolve);
  parentPort.postMessage({host, id: asked, ...fields});
});

// What a case's build of the page asks for (testbuild/): its authorities, a local model whose calls the test answers, and
// the release the test signs, where it gives one.
const modelCalls = new Map();
let modelCallCount = 0;
if (test) {
  globalThis.sidecarPageTest = {
    roots: test.roots,
    device: JSON.stringify(test.device),
    release: test.release ? JSON.stringify(test.release) : undefined,
    names: test.names,
    ask(request, answered) {
      modelCallCount += 1;
      modelCalls.set(modelCallCount, answered);
      parentPort.postMessage({host: "model", call: modelCallCount, request: JSON.parse(request)});
      return modelCallCount;
    },
    leave(call) {
      if (modelCalls.delete(call)) parentPort.postMessage({host: "model", call, left: true});
    },
  };
}

// The host grants a lock and hears when its holder is done with it, or is told by this thread's end.
const locks = {
  async request(name, options, callback) {
    const {granted, lock} = await ask("lock", {name, ifAvailable: options.ifAvailable === true});
    if (!granted) return callback(null);
    try {
      return await callback({name, mode: "exclusive"});
    } finally {
      parentPort.postMessage({host: "unlock", lock});
    }
  },
};

// The stand-in IndexedDB holds a database here while the host keeps its committed records.
const {installFakeIndexedDb} = await import(indexedDbScript);
const control = installFakeIndexedDb(globalThis);
const memory = globalThis.indexedDB;
let changes = [];
const committed = (database, store, key, value) => {
  // a commit writes its records in one go, so they reach the host together
  if (changes.length === 0) {
    queueMicrotask(() => {
      parentPort.postMessage({host: "commit", changes});
      changes = [];
    });
  }
  changes.push({database, version: control.databases.get(database).version, store, key, value});
};
const observe = (name) => {
  for (const [store, records] of control.databases.get(name).stores) {
    if (records.observed) continue;
    records.observed = true;
    const {set, delete: remove} = Map.prototype;
    records.set = (key, value) => { committed(name, store, key, value); return set.call(records, key, value); };
    records.delete = (key) => { committed(name, store, key, undefined); return remove.call(records, key); };
  }
};
const openInMemory = (name, version, upgrade) => new Promise((resolve, reject) => {
  const request = memory.open(name, version);
  request.onupgradeneeded = (event) => upgrade(request, event);
  request.onsuccess = () => resolve(request.result);
  request.onerror = () => reject(request.error);
});
globalThis.indexedDB = {
  open(name, version) {
    const request = {result: undefined, error: null, transaction: null, onsuccess: null, onerror: null, onupgradeneeded: null, onblocked: null};
    (async () => {
      if (!control.databases.has(name)) {
        const kept = await ask("read", {database: name});
        if (kept.stores) {
          const filling = await openInMemory(name, kept.version, (opening) => {
            for (const store of kept.stores.keys()) opening.result.createObjectStore(store);
          });
          filling.close();
          for (const [store, records] of kept.stores) {
            for (const [key, value] of records) control.setRaw(name, store, key, value);
          }
        }
      }
      request.result = await openInMemory(name, version, (opening, event) => {
        request.result = opening.result;
        // the page ends an upgrade that would make a database it only asked for: none is made then, here or in the host
        request.transaction = opening.transaction;
        request.onupgradeneeded?.({target: request, oldVersion: event.oldVersion, newVersion: event.newVersion});
        request.transaction = null;
      });
      const {stores} = control.databases.get(name);
      parentPort.postMessage({host: "stores", database: name, version: control.databases.get(name).version, stores: Array.from(stores.keys())});
      observe(name);
      request.onsuccess?.({target: request});
    })().catch((error) => {
      request.result = undefined;
      request.error = error;
      request.onerror?.({target: request});
    });
    return request;
  },
};

// Where the person's setting blocks a site's storage, the call itself throws.
if (storageBlocked) {
  globalThis.indexedDB = {open() { throw new DOMException("The operation is insecure.", "SecurityError"); }};
}

const listeners = [];
parentPort.on("message", (message) => {
  if (message.host === "answer") {
    waiting.get(message.id)?.(message);
    waiting.delete(message.id);
  } else if (message.host === "memory") {
    parentPort.postMessage({host: "memory", id: message.id, byteCount: linear.reduce((sum, memory) => sum + memory.buffer.byteLength, 0)});
  } else if (message.host === "model") {
    modelCalls.get(message.call)?.(message.line);
  } else {
    listeners.forEach((listener) => listener({data: message.data}));
  }
});
Object.defineProperty(globalThis, "navigator", {value: {locks, onLine: true, storage: originStorage(files, storageBlocked)}, configurable: true});
globalThis.FileSystemFileHandle = FileHandle;
globalThis.addEventListener = (kind, listener) => { if (kind === "message") listeners.push(listener); };
// a program with a Worker of its own ends that Worker
globalThis.close = () => process.exit();
globalThis.postMessage = (data, transfer) => parentPort.postMessage({host: "message", data}, transfer);
const {serveWorker} = await import(workerScript);
serveWorker(globalThis);
parentPort.postMessage({host: "ready"});
