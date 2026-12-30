// The person at ur.io/app, for SITE-11 (user_site11_test.go): what they press, what they type, and what the page shows.
// The page runs it in every document that it opens.
globalThis.site11 = (() => {
  const limitMillis = 120_000;
  const until = async (what, read) => {
    const end = Date.now() + limitMillis;
    for (;;) {
      const found = await read();
      if (found) return found;
      if (end < Date.now()) throw new Error(`${what} does not come. The page: ${document.body?.innerText.slice(0, 2000)}`);
      await new Promise((resolve) => { setTimeout(resolve, 50); });
    }
  };
  const drawn = (element) => 0 < element.getClientRects().length;
  const find = (root, selector) => [...(root?.querySelectorAll(selector) ?? [])].find(drawn);
  const button = (root, name) => [...root.querySelectorAll("button")].find((each) => drawn(each) && !each.disabled && each.textContent.trim() === name);
  const field = (name) => [...document.querySelectorAll("input")].find((each) => drawn(each) &&
    (each.getAttribute("aria-label") === name || [...each.labels].some((label) => label.textContent.trim() === name)));
  const ask = () => find(document, '[data-acceptance="sign-in-again"]');
  const fill = (input, value) => {
    // React hears of a value that was set the way a keyboard sets it
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value").set.call(input, value);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  };
  const answer = (request) => new Promise((resolve, reject) => {
    request.onsuccess = () => resolve(request.result);
    request.onerror = () => reject(request.error);
  });
  return {
    asks: () => Boolean(ask()),
    asked: () => until("the question for the sign-in", ask).then((dialog) => dialog.innerText),
    press: async (name) => { (await until(`the button ${name}`, () => button(document, name))).click(); },
    pressable: (name) => Boolean(button(document, name)),
    type: async (name, value) => { fill(await until(`the field ${name}`, () => field(name)), value); },
    typable: (name) => Boolean(field(name)),
    // The words of what selector names, once it stands there with all of them.
    reads: (selector, ...words) => until(`${words.join(", ")} at ${selector}`, () => {
      const shown = find(document, selector)?.innerText ?? "";
      return words.every((word) => shown.includes(word)) && shown;
    }),
    closeAsk: async () => {
      (await until("the way out of the question", () => find(ask(), 'button[aria-label="Close"]') ?? (ask() && button(ask(), "Close")))).click();
      await until("the end of the question", () => !ask());
    },
    signIn: async (login, password) => {
      fill(await until("the field for the address", () => find(ask(), '[data-acceptance="login-user-auth"]')), login);
      (await until("the address's button", () => find(ask(), '[data-acceptance="login-user-auth-submit"]:not(:disabled)'))).click();
      const secret = await until("the field for the password", () => find(ask(), 'input[type="password"]'));
      fill(secret, password);
      (await until("the password's button", () => button(ask(), "Continue"))).click();
      await until("the end of the question", () => !ask());
    },
    // Another page of the app, as by a link of its own: the document stays.
    go: async (path) => {
      history.pushState({}, "", path);
      dispatchEvent(new PopStateEvent("popstate"));
    },
    // Everything that this browser still has once the page is gone.
    stored: async () => {
      const found = [{ ...localStorage }, { ...sessionStorage }, document.cookie, history.state, location.href];
      for (const { name } of await indexedDB.databases()) {
        const database = await answer(indexedDB.open(name));
        for (const store of database.objectStoreNames) {
          const rows = database.transaction(store).objectStore(store);
          found.push(await answer(rows.getAllKeys()), await answer(rows.getAll()));
        }
        database.close();
      }
      for (const name of await caches.keys()) {
        const cache = await caches.open(name);
        for (const request of await cache.keys()) found.push(request.url, await (await cache.match(request)).text());
      }
      return JSON.stringify(found);
    },
  };
})();
