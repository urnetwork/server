// What the key origin's frame draws ur's own private input dialog with (loader.js's PrivateInputDialog), and the person
// in front of it: they read the words in the order they stand there, type into the masked fields, tick a box and press a
// button. An element takes no style attribute and no markup, which the key origin's policy refuses.

// A click or a key of the person's own.
const own = (fields = {}) => ({isTrusted: true, ...fields});

class FrameElement {
  constructor(name) {
    Object.assign(this, {name, children: [], style: {}, attributes: {}, listeners: {}, textContent: "", value: "", type: "", checked: false, disabled: false});
  }
  append(...children) { this.children.push(...children); }
  replaceChildren(...children) { this.children = children; }
  setAttribute(name, value) {
    if (name === "style") throw new Error("the key origin's policy refuses a style attribute");
    this.attributes[name] = value;
  }
  addEventListener(type, listener) { (this.listeners[type] ??= []).push(listener); }
  focus() {}
  act(type, event) { for (const listener of this.listeners[type] ?? []) listener(event); }
  all(name) { return [...(this.name === name ? [this] : []), ...this.children.flatMap((child) => child.all(name))]; }
  get words() { return [this.textContent, ...this.children.map((child) => child.words)].filter(Boolean).join("\n"); }
}

// The frame's document, empty until a dialog opens.
export class FrameDocument {
  constructor() {
    this.visibilityState = "visible";
    this.body = new FrameElement("body");
    this.documentElement = new FrameElement("html");
  }
  addEventListener() {}
  removeEventListener() {}
  createElement(name) { return new FrameElement(name); }

  // What the person does: the masked fields' values in order, the boxes to tick by the words beside them, a button by
  // its own. The answer is what stands there afterwards, with no field's value, only whether it holds one.
  act({type = [], tick = [], press}) {
    const fields = this.body.all("input").filter((input) => input.type !== "checkbox");
    type.forEach((value, index) => {
      if (!fields[index] || fields[index].disabled) throw new Error("no such field to type in: " + index);
      fields[index].value = value;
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
      words: this.body.words, fields: this.body.all("input").map(({type: kind, value, checked, disabled}) => ({type: kind, filled: value !== "", checked, disabled})),
      buttons: this.body.all("button").map(({textContent}) => textContent),
    };
  }
}
