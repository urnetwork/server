// The fake engine reads only an engine module and verified fixture bytes. Its
// storage uses the real Chromium Storage Buckets and OPFS interfaces.
const violations = [];
addEventListener('securitypolicyviolation', event => violations.push(event.violatedDirective));
const identity = crypto.randomUUID();

const methods = {
  identity: () => identity,
  violations: () => violations,
  turn({turn, loseDevice}) {
    if (loseDevice) return {engine: identity, reason: 'engine_failed'};
    return {engine: identity, answer: 'fixture reply to ' + turn};
  },
  async probe() {
    const adapter = await navigator.gpu?.requestAdapter();
    if (!adapter || adapter.info.isFallbackAdapter) {
      return {reason: 'webgpu-unavailable', alternative: 'desktop-app'};
    }
    return {reason: '', alternative: ''};
  },
  async cacheModel({apiOrigin}) {
    const module = await fetch('/engine.wasm', {credentials: 'omit'}).catch(error => {
      throw new Error('engine module: ' + error.message);
    });
    await WebAssembly.compile(await module.arrayBuffer());
    const response = await fetch(apiOrigin + '/model-chunk', {credentials: 'omit'}).catch(error => {
      throw new Error('model chunk: ' + error.message);
    });
    if (!response.ok) throw new Error('model fixture unavailable');
    const bytes = await response.arrayBuffer();
    const digest = [...new Uint8Array(await crypto.subtle.digest('SHA-256', bytes))]
      .map(byte => byte.toString(16).padStart(2, '0')).join('');
    if (digest !== '<fixture model sha256>') throw new Error('model fixture failed verification');
    const bucket = await navigator.storageBuckets.open('ur-models', {persisted: false});
    const directory = await bucket.getDirectory();
    const file = await directory.getFileHandle('fixture-model', {create: true});
    const access = await file.createSyncAccessHandle();
    try {
      access.write(bytes, {at: 0});
      access.flush();
    } finally {
      access.close();
    }
    return {byteCount: bytes.byteLength, persisted: await bucket.persisted()};
  },
  async modelSize() {
    if (!(await navigator.storageBuckets.keys()).includes('ur-models')) return 0;
    const bucket = await navigator.storageBuckets.open('ur-models');
    const directory = await bucket.getDirectory();
    const handle = await directory.getFileHandle('fixture-model');
    return (await handle.getFile()).size;
  },
};

addEventListener('message', async ({data: {id, method, args}}) => {
  try {
    if (!Object.hasOwn(methods, method)) throw new Error('unknown engine fixture method');
    postMessage({id, result: await methods[method](args)});
  } catch (error) {
    postMessage({id, error: error.message});
  }
});
