// What a visitor sees on ur.io/products, read from the page Chromium draws, for TIER-18 and TIER-20. The stack's
// geometry is read as the site's own browser test reads it (ur.io/react/tests/products-stack.browser.test.mjs).
window.tierPage = (() => {
  const flat = (el) => (el ? el.textContent.replace(/\s+/g, " ").trim() : null);
  const all = (selector, root = document) => [...root.querySelectorAll(selector)];
  const one = (selector, root = document) => root.querySelector(selector);
  // An element's parts as they stand on its lines, which its text alone runs together.
  const parts = (el) => [...el.childNodes].map(flat).filter(Boolean).join(" ");
  const box = (el) => {
    const r = el.getBoundingClientRect();
    return { left: r.left, top: r.top, right: r.right, bottom: r.bottom };
  };
  const center = (el) => {
    const r = el.getBoundingClientRect();
    return [r.left + r.width / 2, r.top + r.height / 2];
  };

  // Settles on the frame after check first answers something. A page that never gets there fails with the check it
  // missed, well inside the browser's life.
  const untilMost = 60000;
  const until = (check) =>
    new Promise((resolve, reject) => {
      const start = performance.now();
      const look = () => {
        const seen = check();
        if (seen) resolve(seen);
        else if (untilMost < performance.now() - start) reject(new Error(`the page never reached ${check}`));
        else requestAnimationFrame(look);
      };
      look();
    });
  const frames = async (count) => {
    for (let i = 0; i < count; i++) await new Promise((resolve) => requestAnimationFrame(resolve));
  };

  // Whether the live read of the plans and prices has ended, with an answer or without one, and every app screen of
  // the stack has loaded: until then the page holds the places of both.
  const settled = () =>
    !one("table[aria-busy]", one("#comparison").closest("section")) && all(".uiwrap").every((screen) => screen.childElementCount > 0);

  const rowsOf = (table) =>
    all("tbody tr", table).map((row) => ({
      // A row's note stands under its name.
      name: flat(one("th", row).firstChild),
      note: flat(one("th small", row)),
      cells: all("td", row).map((cell) => flat(cell) || (one("svg", cell) ? "yes" : "")),
    }));

  // Why the page has no live prices, and the way to read them again: under the cards, empty while they are there.
  const notice = () => one("#free-trial-panel").previousElementSibling;

  // The hero, the plan cards, the comparison and the words about paying.
  const plans = () => {
    const cards = [...one("#free-trial-panel").parentElement.firstElementChild.children].map((card) => ({
      name: flat(one("h3", card)),
      words: flat(card),
      lines: all("li", card).map(flat),
      button: flat(one("button", card)),
    }));
    const table = one("table", one("#comparison").closest("section"));
    const encryption = one('[data-claim="encryption"]');
    const audit = one('[data-claim="audit"]');
    return {
      heading: flat(one("h1")),
      cards,
      columns: all("thead th", table).slice(1).map((th) => ({ name: flat(th.firstChild), price: flat(one("small", th)) })),
      rows: rowsOf(table),
      encryption: flat(encryption),
      audit: flat(audit),
      auditPath: audit && one("a", audit).getAttribute("href"),
      auditInside: !!audit && encryption.contains(audit),
      notice: flat(notice()),
      words: flat(document.body),
    };
  };

  // "What credits buy", with its raw columns open or shut, and the comparison with frontier models. The table of the
  // models is there once the list is read; before that, and without the list, the page has no model and no price.
  const prices = () => {
    const section = one("#what-credits-buy").closest("section");
    const models = one("[data-open]", section);
    const cells = (row) => all("td", row).map(flat);
    const local = models && one("[data-local-model]", models);
    const card = one("#frontier-comparison")?.closest("section");
    return {
      listed: !!models,
      open: models?.dataset.open === "true",
      columns: models ? all("thead th", models).map(flat) : [],
      local: local && {
        name: local.dataset.localModel,
        row: parts(one("th", local)),
        cells: cells(local),
        first: local === one("tbody", models).firstElementChild,
        context: flat(one("[data-local-context]", models)),
        remote: flat(one("[data-local-remote]", models)),
      },
      models: all("[data-model]", section).map((row) => ({ name: row.dataset.model, words: parts(one("th", row)), cells: cells(row) })),
      shapes: all("[data-shape]", section).map((row) => ({ name: row.dataset.shape, words: parts(one("th", row)), cells: cells(row) })),
      storage: flat(one('[data-item="storage"] td', section)),
      search: flat(one('[data-item="search"] td', section)),
      words: flat(section),
      frontier: card && {
        words: flat(card),
        lead: flat(one("p", card)),
        rows: all("tbody tr", card).map((row) => ({
          name: row.dataset.frontierRow || row.dataset.frontierLocal,
          words: parts(one("th", row)),
          goodFor: flat(one("[data-frontier-good-for]", row)),
          score: flat(one("td", row)),
          cells: all("[data-lab]", row).map((cell) => ({ lab: cell.dataset.lab, words: parts(cell) })),
        })),
      },
    };
  };

  const selected = () => all("[data-cap-main][aria-expanded=true]").map((button) => button.closest("[data-cap]").dataset.cap);
  const captions = () =>
    all("[data-cap]").map((cap) => ({
      key: cap.dataset.cap,
      number: one("[data-cap-main] > div", cap).firstChild.textContent.trim(),
      title: flat(one("h3", cap)),
    }));
  // Where a layer's plane stands on the screen. Its callout's anchor is on the plane's left or right edge, which the
  // tilted camera moves up or down.
  const height = (key) => center(one(`[data-layer="${key}"]`))[1];

  // A selection's picture: each layer's height, each leader's two ends, and what stands at the face of the layer, an app
  // screen or a drawing.
  const layers = (key) => {
    const screen = one(`[data-layer="${key}"][data-screen] .uiwrap`);
    const face = screen ?? one(`[data-layer="${key}"] svg g[class]`);
    face?.scrollIntoView({ block: "center", behavior: "instant" });
    const row = one("[data-stage-row]").getBoundingClientRect();
    const state = { heights: {}, chassis: center(one("[data-anch-chassis]").parentElement)[1], leaders: [], face: [] };
    for (const layer of all("[data-layer]")) state.heights[layer.dataset.layer] = height(layer.dataset.layer);
    for (const leader of all("[data-leader]")) {
      const layer = leader.dataset.leader;
      const [ax, ay] = center(one(`[data-layer="${layer}"] [data-anch]`));
      const [fx, fy] = leader.dataset.from.split(",").map(Number);
      const [tx, ty] = leader.dataset.to.split(",").map(Number);
      const card = one(`[data-cap="${layer}"]`).getBoundingClientRect();
      state.leaders.push({
        layer,
        off: Math.hypot(fx - (ax - row.left), fy - (ay - row.top)),
        ends: ty >= card.top - row.top - 1 && ty <= card.bottom - row.top + 1 &&
          Math.min(Math.abs(tx - (card.left - row.left)), Math.abs(tx - (card.right - row.left))) <= 12,
      });
    }
    if (face) {
      const b = face.getBoundingClientRect();
      // The plate leans, so a corner of the box around it lies beside it: a point of a screen is where a mark laid on the
      // screen comes out.
      const place = (u, v) => {
        if (!screen) return [b.left + b.width * u, b.top + b.height * v];
        const mark = screen.appendChild(document.createElement("i"));
        mark.style.cssText = `position: absolute; left: ${u * 100}%; top: ${v * 100}%;`;
        const { x, y } = mark.getBoundingClientRect();
        mark.remove();
        return [x, y];
      };
      for (const [u, v] of [[0.5, 0.5], [0.25, 0.3], [0.75, 0.3], [0.25, 0.7], [0.75, 0.7]]) {
        const el = document.elementFromPoint(...place(u, v));
        // Between two cards of a screen the scene that holds the layer takes the pointer, and nothing covers the plate.
        const holds = el?.contains(one(`[data-layer="${key}"]`));
        state.face.push(el?.closest("[data-layer]")?.dataset.layer ?? (holds ? key : ""));
      }
    }
    return state;
  };
  // Chooses a layer by its callout. One layer is always open: until one is chosen, and once it is let go by a second
  // press, that is the one the timeline has reached.
  const select = async (key) => {
    one(`[data-cap="${key}"] [data-cap-main]`).click();
    await until(() => selected().join() === key);
    return layers(key);
  };

  // The beam's base ring on the screen, sampled along its path.
  const ring = () => {
    const path = one("[data-beam] svg:not([data-ring]) path");
    const svg = path.ownerSVGElement;
    const b = svg.getBoundingClientRect();
    const sx = b.width / svg.width.baseVal.value;
    const sy = b.height / svg.height.baseVal.value;
    const m = path.getCTM();
    const points = [];
    const length = path.getTotalLength();
    for (let i = 0; i < 240; i++) {
      const p = path.getPointAtLength((length * i) / 240);
      points.push([b.left + (m.a * p.x + m.c * p.y + m.e) * sx, b.top + (m.b * p.x + m.d * p.y + m.f) * sy]);
    }
    return points;
  };
  const inside = ([x, y], points) => {
    let hit = false;
    for (let i = 0, j = points.length - 1; i < points.length; j = i++) {
      const [xi, yi] = points[i];
      const [xj, yj] = points[j];
      if (yi > y !== yj > y && x < ((xj - xi) * (y - yi)) / (yj - yi) + xi) hit = !hit;
    }
    return hit;
  };
  const beam = async () => {
    one("[data-stage]").scrollIntoView({ block: "end", behavior: "instant" });
    await frames(2);
    const points = ring();
    const corners = (b) => [[b.left, b.top], [b.right, b.top], [b.left, b.bottom], [b.right, b.bottom]];
    const labels = all("[data-net-label]").map((el) => ({ key: el.dataset.netLabel, words: flat(el), ...box(el) }));
    const phone = box(one('[data-layer="route"] [data-anch-c]'));
    const section = box(one("[data-stage-row]").closest("section"));
    const overlaps = [];
    for (const [i, a] of labels.entries()) {
      for (const b of labels.slice(i + 1)) {
        if (a.left < b.right && b.left < a.right && a.top < b.bottom && b.top < a.bottom) overlaps.push(`${a.key} ${b.key}`);
      }
    }
    // the rings are drawn before the scene, so every layer paints over them
    const order = one("[data-beam]").compareDocumentPosition(one("[data-scene]"));
    return {
      labels: labels.map(({ key, words }) => ({ key, words })),
      devices: all("[data-sat-plate]").length,
      outside: [
        ...all("[data-sat-plate]").filter((el) => corners(box(el)).some((c) => !inside(c, points))).map(() => "a device"),
        ...labels.filter((b) => corners(b).some((c) => !inside(c, points))).map((b) => b.key),
        ...(inside([phone.left, phone.top], points) ? [] : ["the phone"]),
      ],
      overlaps,
      below: Math.max(...points.map((p) => p[1])) - section.bottom,
      fade: one("[data-beam]").style.getPropertyValue("--fade"),
      behind: (order & Node.DOCUMENT_POSITION_FOLLOWING) !== 0,
      pointer: getComputedStyle(one("[data-beam]")).pointerEvents,
    };
  };

  // Whether the stack stands open and still.
  const still = async () => {
    const pose = () => one("[data-object]").style.transform + all("[data-layer]").map((el) => el.style.transform).join();
    const before = pose();
    await frames(30);
    return {
      selected: selected(),
      scrub: one("[data-scrub]").value,
      rings: all("[data-ring]").length,
      moving: document.getAnimations().filter((a) => a.effect?.target?.matches?.("[data-ring], [data-mring]") && a.playState === "running").length,
      beam: getComputedStyle(one("[data-beam]")).visibility,
      network: getComputedStyle(one("[data-net-labels]")).visibility,
      still: pose() === before,
      wide: document.documentElement.scrollWidth - document.documentElement.clientWidth,
    };
  };

  // The points of the phone's tabs where a press would reach something else.
  const tabs = async () => {
    one('[data-tab="connect"]').click();
    await until(() => one("[data-scrub]").value === "0");
    one("[data-tabbar]").scrollIntoView({ block: "center", behavior: "instant" });
    await frames(2);
    const missed = [];
    for (const tab of all("[data-tab]")) {
      const marks = [];
      const keep = tab.style.position;
      tab.style.position = "relative";
      for (const u of [0.12, 0.5, 0.88]) {
        for (const v of [0.15, 0.5, 0.85]) {
          const mark = document.createElement("i");
          mark.style.cssText = `position:absolute;left:${u * 100}%;top:${v * 100}%;width:1px;height:1px`;
          tab.appendChild(mark);
          marks.push(mark);
        }
      }
      const points = marks.map((mark) => { const r = mark.getBoundingClientRect(); return [r.left + 0.5, r.top + 0.5]; });
      marks.forEach((mark) => mark.remove());
      tab.style.position = keep;
      for (const [x, y] of points) {
        if (document.elementFromPoint(x, y)?.closest("[data-tab]") !== tab) missed.push(tab.dataset.tab);
      }
    }
    return { tabs: all("[data-tab]").map((tab) => tab.dataset.tab), missed };
  };

  // A visitor scrolling to the network: the stack opens as it goes and the rings rise. Once the network is open and
  // they scroll on, the camera comes down to the horizon, and the rings give way to it.
  const scroll = async () => {
    const start = one("[data-scrub]").value;
    document.documentElement.style.scrollBehavior = "auto";
    const rings = () => document.getAnimations().filter((a) => a.effect?.target?.matches?.("[data-ring]") && a.playState === "running").length;
    const opened = () => one("[data-scrub]").value === "1000" && selected().join() === "route";
    const end = one("[data-stage]").getBoundingClientRect().bottom + window.scrollY - 500;
    for (let y = window.scrollY; y < end && !opened(); y += 40) {
      window.scrollTo(0, y);
      // the stack follows the scroll in its own time
      for (let still = 0, was = ""; still < 10; await frames(1)) {
        const now = one("[data-scrub]").value;
        still = now === was ? still + 1 : 0;
        was = now;
      }
    }
    await until(opened);
    const rising = await until(() => (rings() >= 4 ? rings() : 0));
    window.scrollTo(0, end);
    await until(() => opened() && one("[data-hold][data-lowered]") && rings() === 0);
    return { start, rising };
  };

  // The person asks for another try where the prices couldn't be read.
  const again = () => one("button", notice()).click();

  return { flat, all, one, until, frames, settled, plans, prices, again, captions, select, beam, still, tabs, scroll };
})();
