// This stand-in holds data in the default bucket as the page Worker does.
function openState(network) {
  return new Promise((resolve, reject) => {
    const opening = indexedDB.open('fixture-page-' + network, 1);
    opening.onupgradeneeded = () => opening.result.createObjectStore('state');
    opening.onsuccess = () => resolve(opening.result);
    opening.onerror = () => reject(opening.error);
  });
}

addEventListener('message', async ({data: {id, method, args}}) => {
  try {
    if (method !== 'read' && method !== 'put') throw new Error('unknown page fixture method');
    const database = await openState(args.network);
    try {
      const result = await new Promise((resolve, reject) => {
        const transaction = database.transaction('state', method === 'put' ? 'readwrite' : 'readonly');
        const store = transaction.objectStore('state');
        const request = method === 'put' ? store.put(args.value, 'run') : store.get('run');
        transaction.oncomplete = () => resolve(request.result ?? null);
        transaction.onabort = () => reject(transaction.error);
      });
      postMessage({id, result});
    } finally {
      database.close();
    }
  } catch (error) {
    postMessage({id, error: error.message});
  }
});
