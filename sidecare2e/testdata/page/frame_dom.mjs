// What the key origin draws its own sheets in (loader.js's openGuardedSheet, openPrivateSheet and their like): the frame in
// ur.io's page, or a window of its own that a press in the frame opened, as Chromium has them. The sheets themselves are the
// loader's. And the person in front of them, who reads the words in the order they stand there, types into the fields, ticks
// a box and presses a button once they have read what is there. An element takes no style attribute and no markup, which the
// key origin's policy refuses.

// How long something stands before the person presses on it, longer than the sheets answer nothing after a new look
// (loader.js's settleMillis). How long they wait for a button that isn't there yet. How often both are looked at.
const readMillis = 1500;
const waitMillis = 60 * 1000;
const lookMillis = 50;

// Elements whose words stand in their parent's line.
const inline = new Set(["bdi", "span", "b"]);

// Something the person does at an element.
const own = (type) => ({type, isTrusted: true, preventDefault() {}});

const wait = (millis) => new Promise((resolve) => { setTimeout(resolve, millis); });

// A run of text in an element.
class Words {
  constructor(text) { Object.assign(this, {textContent: String(text), parentNode: null}); }
  get words() { return this.textContent; }
}

class FrameElement {
  constructor(localName, document) {
    Object.assign(this, {localName, ownerDocument: document, childNodes: [], parentNode: null, style: {}, attributes: {}, listeners: {}, value: "", type: "",
      checked: false, disabled: false, open: false, scrollTop: 0, isHidden: false});
    const classes = new Set();
    this.classList = {
      contains: (name) => classes.has(name),
      toggle: (name, isOn) => { if (isOn) classes.add(name); else classes.delete(name); },
    };
  }

  get children() { return this.childNodes.filter((node) => node instanceof FrameElement); }
  get firstChild() { return this.childNodes[0] ?? null; }
  get textContent() { return this.childNodes.map((node) => node.textContent).join(""); }
  // the same text again is no new look
  set textContent(text) { if (text !== this.textContent) this.replaceChildren(...(text === "" ? [] : [text])); }
  get hidden() { return this.isHidden; }
  set hidden(isHidden) {
    if (isHidden === this.isHidden) return;
    this.isHidden = isHidden;
    this.ownerDocument.changed();
  }

  append(...nodes) {
    for (const each of nodes) {
      const node = each instanceof FrameElement ? each : new Words(each);
      node.parentNode?.drop(node);
      node.parentNode = this;
      this.childNodes.push(node);
    }
    this.ownerDocument.changed();
  }
  replaceChildren(...nodes) {
    for (const node of this.childNodes) node.parentNode = null;
    this.childNodes = [];
    this.append(...nodes);
  }
  drop(node) { this.childNodes = this.childNodes.filter((other) => other !== node); }
  remove() {
    this.parentNode?.drop(this);
    this.parentNode = null;
    this.ownerDocument.changed();
  }

  showModal() {
    this.open = true;
    this.ownerDocument.changed();
  }
  close() { this.open = false; }
  focus() {}
  scrollIntoView() {}
  setAttribute(name, value) {
    if (name === "style") throw new Error("the key origin's policy refuses a style attribute");
    this.attributes[name] = value;
  }
  addEventListener(type, listener) { (this.listeners[type] ??= []).push(listener); }
  removeEventListener(type, listener) { this.listeners[type] = (this.listeners[type] ?? []).filter((other) => other !== listener); }
  act(type) { for (const listener of this.listeners[type] ?? []) listener(own(type)); }

  // Whether the document draws it: it stands in it, and neither it nor what it stands in is hidden or a closed dialog.
  get isDrawn() {
    if (this.isHidden || this.localName === "dialog" && !this.open) return false;
    return this === this.ownerDocument.body || this.parentNode !== null && this.parentNode.isDrawn;
  }
  // All of that name that the document draws, in the order they stand there.
  all(name) { return [...(this.localName === name && this.isDrawn ? [this] : []), ...this.children.flatMap((child) => child.all(name))]; }
  get words() {
    if (!this.isDrawn) return "";
    let line = "";
    const lines = [];
    for (const node of this.childNodes) {
      if (node instanceof Words || inline.has(node.localName)) line += node.words;
      else {
        lines.push(line, node.words);
        line = "";
      }
    }
    return [...lines, line].filter(Boolean).join("\n");
  }
}

// The document of one window, empty until a sheet opens.
class FrameDocument {
  constructor(window) {
    Object.assign(this, {defaultView: window, visibilityState: "visible", readyState: "complete", adoptedStyleSheets: [], listeners: {}, changedAt: 0});
    this.body = new FrameElement("body", this);
    this.documentElement = new FrameElement("html", this);
    this.permissionsPolicy = {allowsFeature: (feature) => window.allows(feature)};
  }
  createElement(name) { return new FrameElement(name, this); }
  hasFocus() { return true; }
  addEventListener(type, listener) { (this.listeners[type] ??= []).push(listener); }
  removeEventListener(type, listener) { this.listeners[type] = (this.listeners[type] ?? []).filter((other) => other !== listener); }

  // Something looks another way from now on.
  changed() { this.changedAt = performance.now(); }

  // The person goes to another tab or comes back.
  show(isVisible) {
    this.visibilityState = isVisible ? "visible" : "hidden";
    for (const listener of this.listeners.visibilitychange ?? []) listener(own("visibilitychange"));
  }
}

// What Chromium tells a frame of an element, isVisible among it: here the person sees all of one that is drawn, or nothing.
class IntersectionObserverEntry {
  constructor(target, isSeen) { Object.assign(this, {target, isIntersecting: isSeen, intersectionRatio: isSeen ? 1 : 0, isSeen}); }
  get isVisible() { return this.isSeen; }
}

// A window with a document of the key origin's: the frame in ur.io's page, which isShown answers for, or one of its own that
// has no parent. credentials(isFramed) are the browser's passkeys as they are asked for there, and allows(feature) says what
// the page's policy lets the frame do.
export class FrameWindow {
  constructor({parent = null, hash = "", navigator, credentials, isShown = () => true, allows = () => true, ...events}) {
    const window = this;
    const watching = new Set();
    Object.assign(this, events, {
      parent: parent ?? this, location: {pathname: "/v1/", hash}, closed: false, allows, isShown, performance, console, AbortController, IntersectionObserverEntry,
      navigator: {...navigator, credentials: credentials(parent !== null), clipboard: {writeText: async () => {}}},
      CSS: {supports: () => true}, CSSStyleSheet: class { replaceSync(text) { this.text = text; } },
      setTimeout, clearTimeout, setInterval, clearInterval, watching,
      IntersectionObserver: class {
        constructor(told, {delay = 0} = {}) { Object.assign(this, {told, delay, watched: new Map(), timer: null}); }
        observe(element) {
          this.watched.set(element, null);
          this.timer ??= setInterval(() => this.look(), Math.max(this.delay, 16));
          watching.add(this);
        }
        look() {
          const entries = [];
          for (const [element, was] of this.watched) {
            const isSeen = window.isShown() && element.isDrawn;
            if (isSeen === was) continue;
            this.watched.set(element, isSeen);
            entries.push(new IntersectionObserverEntry(element, isSeen));
          }
          if (entries.length === 0) return;
          window.document.changed();
          this.told(entries);
        }
        takeRecords() { return []; }
        disconnect() {
          clearInterval(this.timer);
          this.timer = null;
          this.watched.clear();
          watching.delete(this);
        }
      },
      // a window of the key origin's own, over the page until it is closed
      open: (url, target, features = "") => {
        if (!features.includes("popup")) return null;
        const listeners = {};
        this.popup = new FrameWindow({hash: url.slice(url.indexOf("#")), navigator, credentials,
          addEventListener: (type, listener) => { (listeners[type] ??= []).push(listener); }, removeEventListener() {}});
        this.popup.left = () => { for (const listener of listeners.pagehide ?? []) listener(own("pagehide")); };
        return this.popup;
      },
    });
    this.popup = null;
    this.document = new FrameDocument(this);
  }

  // Ends the window, or the frame with its page.
  close() {
    if (this.closed) return;
    this.closed = true;
    this.popup?.close();
    for (const observer of [...this.watching]) observer.disconnect();
    this.left?.();
  }

  // The document in front of the person.
  get front() { return this.popup !== null && !this.popup.closed ? this.popup : this; }

  // What stands in front of them, with no field's value, only whether it holds one.
  shown() {
    const {front} = this;
    const {body} = front.document;
    if (!front.isShown() || front.document.visibilityState !== "visible") return {words: "", fields: [], buttons: []};
    return {
      words: body.words, fields: ["input", "textarea"].flatMap((name) => body.all(name))
        .map(({type: kind, className, value, checked, disabled}) => ({type: kind, masked: kind === "password" || className === "private", filled: value !== "", checked, disabled})),
      buttons: body.all("button").map(({textContent}) => textContent),
    };
  }

  // Presses the button that reads press, once it can be pressed and all has stood there long enough to be read. The answer is
  // what stood there then, or null where isOver says first that nothing is asked of them any more.
  async press(press, isOver = () => false) {
    for (const start = performance.now(); performance.now() - start < waitMillis; await wait(lookMillis)) {
      if (isOver()) return null;
      const {front} = this;
      if (!front.isShown() || performance.now() - front.document.changedAt < readMillis) continue;
      const button = front.document.body.all("button").find(({textContent, disabled}) => textContent === press && !disabled);
      if (button === undefined) continue;
      const stood = this.shown();
      button.act("click");
      return stood;
    }
    throw new Error(`no button ${JSON.stringify(press)} to press: ${JSON.stringify(this.shown())}`);
  }

  // What the person does: the fields' values in order, the boxes to tick by the words beside them, a button by its own. The
  // answer is what stands there afterwards.
  async act({type = [], tick = [], press}) {
    const {body} = this.front.document;
    const fields = body.all("input").filter((input) => input.type !== "checkbox");
    type.forEach((value, index) => {
      if (!fields[index] || fields[index].disabled) throw new Error("no such field to type in: " + index);
      fields[index].value = value;
      fields[index].act("input");
    });
    for (const words of tick) {
      const box = body.all("label").find((label) => label.words === words)?.all("input")[0];
      if (!box || box.disabled) throw new Error("no such box: " + words);
      box.checked = !box.checked;
      box.act("change");
    }
    if (press !== undefined) await this.press(press);
    return this.shown();
  }
}
