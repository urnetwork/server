// The fixture page sends messages through its cross-origin key frame.
const violations = [];
addEventListener('securitypolicyviolation', event => violations.push(event.violatedDirective));

const pending = new Map();
const frame = document.querySelector('iframe');
const keyOrigin = new URL(frame.dataset.src).origin;
let nextId = 0;
let ready;
const opened = new Promise(resolve => { ready = resolve; });

addEventListener('message', event => {
  if (event.origin !== keyOrigin || event.source !== frame.contentWindow) return;
  if (event.data.ready) {
    ready();
    return;
  }
  const operation = pending.get(event.data.id);
  if (!operation) return;
  pending.delete(event.data.id);
  if (event.data.error) operation.reject(new Error(event.data.error));
  else operation.resolve(event.data.result);
});

window.fixture = {
  async call(method, args) {
    await opened;
    if (method === 'violations') {
      return [...violations, ...await window.fixture.call('frameViolations')];
    }
    const id = ++nextId;
    return new Promise((resolve, reject) => {
      pending.set(id, {resolve, reject});
      frame.contentWindow.postMessage({id, method, args}, keyOrigin);
    });
  },
};
frame.src = frame.dataset.src;
