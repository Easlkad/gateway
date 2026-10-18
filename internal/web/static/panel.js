// gateway panel: polls the gateway's numbers once a second and draws each
// route's last five minutes; sends the "try it" requests with fetch. Every
// number shown comes from the server or from the answers it gave.
"use strict";
(() => {
  const POLL_MS = 1000;
  const SPAN = 300; // seconds of history the server keeps
  const KINDS = ["ok", "client", "server", "limited", "open"];
  const notice = document.getElementById("notice");
  const lists = { routes: document.getElementById("routes"), builtin: document.getElementById("builtin") };
  const routes = new Map(); // name -> {el, f, canvas, series: Map(second -> counts)}
  let last = 0, pausedUntil = 0, timer = 0, colors = {};

  function readColors() {
    const s = getComputedStyle(document.documentElement);
    for (const k of [...KINDS, "line", "muted"]) colors[k] = s.getPropertyValue("--" + k).trim();
  }
  readColors();
  matchMedia("(prefers-color-scheme: dark)").addEventListener("change", () => { readColors(); drawAll(); });

  function say(msg) {
    notice.hidden = !msg;
    notice.textContent = msg || "";
  }

  const ms = (v) => (v === null ? "–" : v < 10 ? `${v.toFixed(1)} ms` : `${Math.round(v)} ms`);
  const secs = (v) => `${Math.ceil(v / 1000)} s`;

  function el(tag, cls, text) {
    const e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text !== undefined) e.textContent = text;
    return e;
  }

  function card(r) {
    const c = el("article", "card route");
    const info = el("div");
    const head = el("header");
    head.append(el("h3", "", r.name));
    const chip = el("span", "chip state");
    head.append(chip);
    const nums = el("p", "nums");
    info.append(head, nums);
    const canvas = el("canvas", "timeline");
    canvas.setAttribute("aria-hidden", "true");
    c.append(info, canvas);
    (r.builtin ? lists.builtin : lists.routes).append(c);
    return { el: c, chip, nums, canvas, series: new Map() };
  }

  function strong(parent, value, label) {
    parent.append(el("strong", "", value), document.createTextNode(` ${label}`));
  }

  function apply(s) {
    document.getElementById("loading")?.remove();
    for (const r of s.routes) {
      let rt = routes.get(r.name);
      if (!rt) routes.set(r.name, (rt = card(r)));
      for (const p of r.series) rt.series.set(p[0], p.slice(1));
      for (const t of rt.series.keys()) if (t <= s.last - SPAN) rt.series.delete(t);
      rt.chip.hidden = !r.breaker;
      rt.chip.dataset.state = r.breaker || "";
      rt.chip.textContent = r.breaker ? `breaker ${r.breaker}` : "";
      const n = rt.nums;
      n.replaceChildren();
      strong(n, r.rps.toFixed(1), "req/s · p50 ");
      n.append(el("strong", "", ms(r.p50)), document.createTextNode(" · p95 "), el("strong", "", ms(r.p95)));
      n.append(el("br"));
      const t = r.totals;
      n.append(document.createTextNode(`5 min: ${t.reduce((a, b) => a + b, 0)} requests · ${t[3]} rate limited · ${t[4]} breaker refusals · ${r.inflight} in flight`));
    }
    last = s.last;
    drawAll();
    canary(s);
    events(s.breakers);
  }

  function drawAll() {
    for (const rt of routes.values()) draw(rt);
  }

  // draw stacks each second's answers by kind, scaled to the busiest second.
  function draw(rt) {
    const c = rt.canvas, dpr = window.devicePixelRatio || 1;
    const W = Math.round(c.clientWidth * dpr), H = Math.round(c.clientHeight * dpr);
    if (!W || !H) return;
    if (c.width !== W || c.height !== H) { c.width = W; c.height = H; }
    const g = c.getContext("2d");
    g.clearRect(0, 0, W, H);
    // Narrow screens show fewer seconds, so a bar stays at least 2 px wide.
    const span = Math.min(SPAN, Math.floor(W / (2 * dpr)));
    let top = 4;
    for (const [t, v] of rt.series) if (t > last - span) top = Math.max(top, v.reduce((a, b) => a + b, 0));
    const pad = 3 * dpr, bw = W / span, scale = (H - 2 * pad) / top;
    for (const [t, v] of rt.series) {
      if (t <= last - span) continue;
      const x = (t - (last - span + 1)) * bw;
      let y = H - pad;
      v.forEach((n, k) => {
        if (!n) return;
        const h = Math.max(n * scale, dpr);
        g.fillStyle = colors[KINDS[k]];
        g.fillRect(x, y - h, Math.max(bw - (bw > 3 ? 1 : 0), 1), h);
        y -= h;
      });
    }
  }

  async function poll() {
    clearTimeout(timer);
    if (document.visibilityState !== "visible") return;
    if (Date.now() >= pausedUntil) {
      try {
        const res = await fetch(`/api/stats?since=${last}`, { headers: { Accept: "application/json" }, cache: "no-store" });
        if (res.ok) {
          say("");
          apply(await res.json());
        } else if (res.status === 429) {
          pausedUntil = Date.now() + Number(res.headers.get("Retry-After") || 2) * 1000;
          say("This page is polling faster than its own rate limit allows; pausing for a moment.");
        } else {
          say(`The gateway answered ${res.status}; retrying.`);
        }
      } catch {
        say("Lost the connection to the gateway; retrying.");
      }
    }
    timer = setTimeout(poll, POLL_MS);
  }
  document.addEventListener("visibilitychange", poll);
  addEventListener("resize", drawAll);

  // kind maps an answer to the colours of the traffic chart.
  function kind(status, res) {
    if (status === 429) return "limited";
    if (status === 503 && res && res.headers.get("Retry-After")) return "open";
    if (status >= 500) return "server";
    if (status >= 400) return "client";
    return "ok";
  }

  function shot(box) {
    const s = el("span", "shot", "…");
    s.dataset.kind = "pending";
    box.append(s);
    return s;
  }

  async function send(url, s) {
    try {
      const res = await fetch(url, { headers: { Accept: "application/json" }, cache: "no-store" });
      await res.text();
      s.textContent = res.status;
      s.dataset.kind = kind(res.status, res);
      s.title = `${res.status} ${res.statusText}`;
      return res;
    } catch {
      s.textContent = "err";
      s.dataset.kind = "server";
      return null;
    }
  }

  // Rate limit demo.
  const echoShots = document.getElementById("echo-shots");
  const echoSum = document.getElementById("echo-sum");
  const echoHeaders = document.getElementById("echo-headers");
  for (const b of document.querySelectorAll("[data-echo]")) {
    b.addEventListener("click", async () => {
      const n = Number(b.dataset.echo);
      for (const x of document.querySelectorAll("[data-echo]")) x.disabled = true;
      echoShots.replaceChildren();
      const shots = Array.from({ length: n }, () => shot(echoShots));
      const all = await Promise.all(shots.map((s) => send("/demo/echo", s)));
      for (const x of document.querySelectorAll("[data-echo]")) x.disabled = false;
      const ok = all.filter((r) => r && r.ok).length, limited = all.filter((r) => r && r.status === 429).length;
      echoSum.textContent = `${ok} allowed, ${limited} refused with 429.`;
      const res = all.filter(Boolean).pop();
      if (!res) return;
      echoHeaders.hidden = false;
      for (const td of echoHeaders.querySelectorAll("[data-h]")) {
        const h = td.dataset.h;
        td.textContent = h === "status" ? `${res.status} ${res.statusText}` : res.headers.get(h) ?? "–";
      }
    });
  }

  // Canary demo.
  const breakButton = document.getElementById("break");
  const breakLabel = breakButton.textContent;
  const poke = document.getElementById("poke");
  const canaryShots = document.getElementById("canary-shots");
  let breaking = false;

  function canary(s) {
    const c = s.canary;
    const state = document.getElementById("canary-state");
    state.textContent = c.broken ? `broken, back in ${secs(c.healsInMs)}` : "healthy";
    const rt = s.routes.find((r) => r.name === "canary");
    const chip = document.getElementById("canary-breaker");
    chip.textContent = rt ? rt.breaker : "–";
    chip.dataset.state = rt ? rt.breaker : "";
    if (!breaking) {
      breakButton.disabled = c.nextBreakInMs > 0;
      breakButton.textContent = c.nextBreakInMs > 0 ? `Can be broken again in ${secs(c.nextBreakInMs)}` : breakLabel;
    }
  }

  breakButton.addEventListener("click", async () => {
    breaking = breakButton.disabled = true;
    try {
      const res = await fetch("/demo/canary/break", { method: "POST", headers: { Accept: "application/json" }, credentials: "same-origin" });
      const body = await res.json().catch(() => null);
      say(res.ok ? "" : (body && body.error) || `The gateway answered ${res.status}.`);
    } catch {
      say("Could not reach the gateway.");
    }
    breaking = false;
    poll();
  });

  poke.addEventListener("click", async () => {
    poke.disabled = true;
    canaryShots.replaceChildren();
    for (let i = 0; i < 5; i++) {
      await send("/demo/canary", shot(canaryShots));
      await new Promise((r) => setTimeout(r, 150));
    }
    poke.disabled = false;
  });

  function events(list) {
    const ol = document.getElementById("events");
    if (!list.length) return;
    ol.replaceChildren(...list.slice().reverse().slice(0, 8).map((e) => {
      const li = el("li");
      const t = el("time", "", new Date(e.at).toLocaleTimeString());
      t.dateTime = new Date(e.at).toISOString();
      li.append(t, el("span", "mono", e.upstream), document.createTextNode(` ${e.from} → ${e.to}`));
      return li;
    }));
  }

  poll();
})();
