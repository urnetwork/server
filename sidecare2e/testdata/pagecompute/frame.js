// Stand-in for the unbuilt page-to-engine bridge. Lock ownership stays in
// the frame so releasing a lock terminates its Worker before anyone starts another.
const {pageOrigin, apiOrigin, network} = document.body.dataset;
const violations = [];
addEventListener('securitypolicyviolation', event => violations.push(event.violatedDirective));

function createWorker(path) {
  const worker = new Worker(path);
  const pending = new Map();
  let nextId = 0;
  worker.addEventListener('message', ({data}) => {
    const operation = pending.get(data.id);
    if (!operation) return;
    pending.delete(data.id);
    if (data.error) operation.reject(new Error(data.error));
    else operation.resolve(data.result);
  });
  worker.addEventListener('error', event => {
    for (const operation of pending.values()) operation.reject(new Error(event.message));
    pending.clear();
  });
  return {
    call(method, args) {
      const id = ++nextId;
      return new Promise((resolve, reject) => {
        pending.set(id, {resolve, reject});
        worker.postMessage({id, method, args});
      });
    },
    close() { worker.terminate(); },
  };
}

const pageWorker = createWorker('/page-worker.js');
const networkPeers = new BroadcastChannel('page-fixture-' + network);
const peerReplies = new Map();
let engine;
let releaseEngine;
let engineAcquisition;
let engineReady;

async function localEngineCall(method, args) {
  if (!engine) throw new Error('the engine is not running');
  return engine.call(method, args);
}

networkPeers.onmessage = async ({data}) => {
  if (data.reply) {
    const operation = peerReplies.get(data.id);
    if (!operation) return;
    peerReplies.delete(data.id);
    if (data.error) operation.reject(new Error(data.error));
    else operation.resolve(data.result);
  } else if (engine) {
    try {
      networkPeers.postMessage({id: data.id, reply: true, result: await localEngineCall(data.method, data.args)});
    } catch (error) {
      networkPeers.postMessage({id: data.id, reply: true, error: error.message});
    }
  }
};

function engineCall(method, args) {
  if (engine) return localEngineCall(method, args);
  const id = crypto.randomUUID();
  return new Promise((resolve, reject) => {
    peerReplies.set(id, {resolve, reject});
    networkPeers.postMessage({id, method, args});
  });
}

let setOwner;
const isOwner = new Promise(resolve => { setOwner = resolve; });
void navigator.locks.request('fixture-network-' + network, {ifAvailable: true}, lock => {
  setOwner(Boolean(lock));
  if (lock) return new Promise(() => {}); // the frame owns the network until it closes
});

async function startEngine() {
  if (!await isOwner) return {state: 'shared', engine: await engineCall('identity')};
  if (engine) return {state: 'ready', engine: await engineCall('identity')};
  if (engineAcquisition) return {state: 'waiting', reason: 'model-in-use-in-another-tab'};

  async function runEngine(opened) {
    const holding = Promise.withResolvers();
    try {
      engine = createWorker('/engine-worker.js');
      releaseEngine = holding.resolve;
      opened.resolve(await localEngineCall('identity'));
      await holding.promise;
    } catch (error) {
      opened.reject(error);
    } finally {
      engine?.close();
      engine = undefined;
      releaseEngine = undefined;
      engineAcquisition = undefined;
    }
  }
  const attempted = Promise.withResolvers();
  engineAcquisition = navigator.locks.request('ur-engine', {ifAvailable: true}, lock => {
    if (lock) return runEngine(attempted);
    attempted.resolve(null);
  });
  const identity = await attempted.promise;
  if (identity) return {state: 'ready', engine: identity};

  const queued = Promise.withResolvers();
  engineReady = queued.promise;
  engineAcquisition = navigator.locks.request('ur-engine', () => runEngine(queued));
  // A pending Web Lock query is an ordering barrier for the wait case.
  if (!(await navigator.locks.query()).pending.some(lock => lock.name === 'ur-engine')) {
    throw new Error('the engine lock did not queue');
  }
  return {state: 'waiting', reason: 'model-in-use-in-another-tab'};
}

async function stopEngine() {
  if (!releaseEngine) throw new Error('there is no owned engine to stop');
  const acquisition = engineAcquisition;
  releaseEngine();
  await acquisition;
  return true;
}

const methods = {
  startEngine,
  waitForEngine: () => engineReady,
  stopEngine,
  async retryTurnAfterGpuLoss(turn) {
    const failed = await localEngineCall('turn', {turn, loseDevice: true});
    if (failed.reason !== 'engine_failed') throw new Error('the fake GPU loss was not observed');
    await stopEngine();
    const restarted = await startEngine();
    if (restarted.state !== 'ready') throw new Error('the engine did not restart');
    const retried = await localEngineCall('turn', {turn});
    return {oldEngine: failed.engine, newEngine: retried.engine, answer: retried.answer};
  },
  probe: () => engineCall('probe'),
  cacheModel: () => engineCall('cacheModel', {apiOrigin}),
  modelSize: () => engineCall('modelSize'),
  async evictModels() {
    await navigator.storageBuckets.delete('ur-models');
    return true;
  },
  putPageState: value => pageWorker.call('put', {network, value}),
  readPageState: () => pageWorker.call('read', {network}),
  async frameViolations() {
    return [...violations, ...await engineCall('violations')];
  },
};

addEventListener('message', async event => {
  if (event.origin !== pageOrigin || event.source !== parent) return;
  const {id, method, args} = event.data;
  try {
    if (!Object.hasOwn(methods, method)) throw new Error('unknown fixture method');
    parent.postMessage({id, result: await methods[method](args)}, pageOrigin);
  } catch (error) {
    parent.postMessage({id, error: error.message}, pageOrigin);
  }
});
parent.postMessage({ready: true}, pageOrigin);
