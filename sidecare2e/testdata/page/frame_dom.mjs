// What the key origin's frame draws its private input sheet with (loader.js's openPrivateSheet), and the person in front of
// it: they read the words in the order they stand there, type into the masked fields, tick a box and press a button. An
// element takes no style attribute and no markup, which the key origin's policy refuses. The browser tells the frame nothing
// of what lies over it, as Firefox and Safari don't.

// A click or a key of the person's own.
const own = (fields = {}) => ({isTrusted: true, ...fields});

class FrameElement {
  constructor(name, document) {
    Object.assign(this, {name, ownerDocument: document, children: [], parent: null, style: {}, attributes: {}, listeners: {}, hidden: false, isOpen: false,
      value: "", type: "", className: "", checked: false, disabled: false});
  }
  get textContent() { return this.children.map((child) => (typeof child === "string" ? child : child.textContent)).join(""); }
  set textContent(text) { this.replaceChildren(...(text === "" ? [] : [String(text)])); }
  append(...children) {
    for (const child of children) if (typeof child !== "string") child.parent = this;
    this.children.push(...children);
  }
  replaceChildren(...children) {
    this.children = [];
    this.append(...children);
  }
  remove() {
    if (this.parent !== null) this.parent.children = this.parent.children.filter((child) => child !== this);
    this.parent = null;
  }
  setAttribute(name, value) {
    if (name === "style") throw new Error("the key origin's policy refuses a style attribute");
    this.attributes[name] = value;
  }
  addEventListener(type, listener) { (this.listeners[type] ??= []).push(listener); }
  removeEventListener(type, listener) { this.listeners[type] = (this.listeners[type] ?? []).filter((other) => other !== listener); }
  focus() {}
  showModal() {
    if (this.isOpen || this.parent === null) throw new DOMException("the dialog can't open", "InvalidStateError");
    this.isOpen = true;
  }
  close() { this.isOpen = false; }
  act(type, event) { for (const listener of this.listeners[type] ?? []) listener(event); }
  // The shown elements of that name in it, itself among them.
  all(name) {
    if (this.hidden) return [];
    return [...(this.name === name ? [this] : []), ...this.children.flatMap((child) => (typeof child === "string" ? [] : child.all(name)))];
  }
  // What a person reads in it: each element on lines of its own, but for one within a sentence.
  get words() {
    if (this.hidden) return "";
    const lines = [""];
    for (const child of this.children) {
      if (typeof child === "string") lines[lines.length - 1] += child;
      else if (child.name === "bdi" || child.name === "span") lines[lines.length - 1] += child.words;
      else lines.push(child.words, "");
    }
    return lines.filter(Boolean).join("\n");
  }
}

// The frame's document, empty until a sheet opens. page is the window of the page that it lies in.
export class FrameDocument {
  constructor(page) {
    this.visibilityState = "visible";
    this.adoptedStyleSheets = [];
    this.defaultView = {parent: page, CSS: {supports: () => true}, CSSStyleSheet: class { replaceSync() {} }};
    this.body = new FrameElement("body", this);
    this.documentElement = new FrameElement("html", this);
  }
  addEventListener() {}
  removeEventListener() {}
  createElement(name) { return new FrameElement(name, this); }

  // What the person does: the masked fields' values in order, the boxes to tick by the words beside them, a button by
  // its own. The answer is what stands there afterwards, with no field's value, only whether it holds one.
  act({type = [], tick = [], press}) {
    const fields = this.body.all("input").filter((input) => input.type !== "checkbox");
    type.forEach((value, index) => {
      if (!fields[index] || fields[index].disabled) throw new Error("no such field to type in: " + index);
      fields[index].value = value;
      fields[index].act("input", own());
    });
    for (const words of tick) {
      const box = this.body.all("label").find((label) => label.words === words)?.all("input")[0];
      if (!box || box.disabled) throw new Error("no such box: " + words);
      box.checked = !box.checked;
      box.act("change", own());
    }
    if (press !== undefined) {
      const button = this.body.all("button").find(({textContent}) => textContent === press);
      if (!button || button.disabled) throw new Error("no such button: " + press);
      button.act("click", own());
    }
    return {
      words: this.body.words,
      fields: this.body.all("input").map(({type: kind, className, value, checked, disabled}) => (
        {type: kind, masked: kind === "password" || className === "private", filled: value !== "", checked, disabled})),
      buttons: this.body.all("button").map(({textContent}) => textContent),
    };
  }
}
