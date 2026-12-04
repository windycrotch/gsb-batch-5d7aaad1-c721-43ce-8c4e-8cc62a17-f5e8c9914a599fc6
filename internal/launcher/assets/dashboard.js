"use strict";
// The imece dashboard, a page of the launcher (imece app) that works while the
// launcher runs the node. All text that comes from other nodes (titles,
// bodies, notes, questions, summaries, names, feedback) is put in the page
// with text nodes only; no markup is ever built from data.
(function () {
  // ---------- token and api ----------
  const API = "/local/v1";
  const TOKEN_KEY = "imece-launcher-token"; // the launcher's: one token for the whole page
  let token = "";

  function loadToken() {
    const params = new URLSearchParams(location.search);
    const fromUrl = params.get("token");
    if (fromUrl) {
      token = fromUrl;
      try { sessionStorage.setItem(TOKEN_KEY, fromUrl); } catch (e) { /* kept in memory only */ }
      params.delete("token");
      const rest = params.toString();
      history.replaceState(null, "", location.pathname + (rest ? "?" + rest : "") + location.hash);
      return;
    }
    try { token = sessionStorage.getItem(TOKEN_KEY) || ""; } catch (e) { token = ""; }
  }

  function authHeaders(extra) {
    return Object.assign({ Authorization: "Bearer " + token }, extra || {});
  }

  async function api(method, path, body, base) {
    const hasBody = body !== undefined;
    const resp = await fetch((base || API) + path, {
      method: method, cache: "no-store",
      headers: authHeaders(hasBody ? { "Content-Type": "application/json" } : {}),
      body: hasBody ? JSON.stringify(body) : undefined,
    });
    const text = await resp.text();
    let data = null;
    try { data = text ? JSON.parse(text) : null; } catch (e) { data = null; }
    if (!resp.ok) {
      const err = new Error((data && data.error) || resp.statusText || "request failed");
      err.status = resp.status;
      throw err;
    }
    return data;
  }

  // ---------- dom helpers ----------
  // h builds an element. Children that are not nodes become text nodes.
  function h(tag, props) {
    const el = document.createElement(tag);
    for (const [k, v] of Object.entries(props || {})) {
      if (v === null || v === undefined || v === false) continue;
      if (k === "class") el.className = v;
      else if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
      else if (k in el) el[k] = v;
      else el.setAttribute(k, v);
    }
    for (const kid of Array.prototype.slice.call(arguments, 2).flat(Infinity)) {
      if (kid === null || kid === undefined || kid === false) continue;
      el.append(kid instanceof Node ? kid : String(kid));
    }
    return el;
  }

  // Text typed into a field survives a re-render.
  const drafts = {};
  function draft(key, el) {
    if (drafts[key] !== undefined) el.value = drafts[key];
    el.addEventListener("input", function () { drafts[key] = el.value; });
    return el;
  }

  let toastTimer = 0;
  function showToast(msg, cls, ms) {
    const t = document.getElementById("toast");
    // A modal dialog covers the page, so the toast moves into the open one.
    const open = document.querySelector("dialog[open]");
    (open || document.getElementById("app")).append(t);
    t.textContent = msg;
    t.className = "show " + cls;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(function () { t.className = ""; }, ms);
  }
  function toast(msg) { showToast(msg, "bad", 8000); }
  function toastOk(msg) { showToast(msg, "ok", 4000); }

  // ---------- icons ----------
  // Inline SVG built with the DOM, so the page needs no image files.
  const NS = "http://www.w3.org/2000/svg";
  const ICONS = {
    check: ["M20 6 9 17l-5-5"],
    x: ["M18 6 6 18", "M6 6l12 12"],
    cancel: ["M12 2a10 10 0 1 0 0 20 10 10 0 0 0 0-20z", "m15 9-6 6", "m9 9 6 6"],
    undo: ["M3 7v6h6", "M21 17a9 9 0 0 0-15-6.7L3 13"],
    reopen: ["M21 12a9 9 0 1 1-3-6.7L21 8", "M21 3v5h-5"],
    chevron: ["m9 18 6-6-6-6"],
    plus: ["M12 5v14", "M5 12h14"],
    users: ["M16 21v-2a4 4 0 0 0-4-4H6a4 4 0 0 0-4 4v2", "M9 3a4 4 0 1 0 0 8 4 4 0 0 0 0-8z", "M22 21v-2a4 4 0 0 0-3-3.9", "M16 3.1a4 4 0 0 1 0 7.8"],
    down: ["m6 9 6 6 6-6"],
    userPlus: ["M16 21v-2a4 4 0 0 0-4-4H6a4 4 0 0 0-4 4v2", "M9 3a4 4 0 1 0 0 8 4 4 0 0 0 0-8z", "M19 8v6", "M22 11h-6"],
    download: ["M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4", "m7 10 5 5 5-5", "M12 15V3"],
    left: ["m15 18-6-6 6-6"],
    first: ["m11 17-5-5 5-5", "m18 17-5-5 5-5"],
    last: ["m13 17 5-5-5-5", "m6 17 5-5-5-5"],
    search: ["M11 3a8 8 0 1 0 0 16 8 8 0 0 0 0-16z", "m21 21-4.3-4.3"],
    trash: ["M3 6h18", "M8 6V4h8v2", "M19 6l-1 14H6L5 6"],
    eye: ["M2 12s3.5-7 10-7 10 7 10 7-3.5 7-10 7S2 12 2 12z", "M12 9a3 3 0 1 0 0 6 3 3 0 0 0 0-6z"],
    eyeOff: ["M3 3l18 18", "M10.6 5.1A10 10 0 0 1 12 5c6.5 0 10 7 10 7a17 17 0 0 1-3.1 4.1", "M6.6 6.6A17 17 0 0 0 2 12s3.5 7 10 7a10 10 0 0 0 5.4-1.6", "M9.9 9.9a3 3 0 0 0 4.2 4.2"],
  };
  function icon(name) {
    const svg = document.createElementNS(NS, "svg");
    svg.setAttribute("viewBox", "0 0 24 24");
    svg.setAttribute("class", "ico");
    svg.setAttribute("aria-hidden", "true");
    for (const d of ICONS[name]) {
      const p = document.createElementNS(NS, "path");
      p.setAttribute("d", d);
      svg.append(p);
    }
    return svg;
  }

  // act makes a button that runs an action: disabled meanwhile, an error shown
  // as a toast, and the data refreshed afterwards.
  function act(label, fn, cls, ic) {
    const btn = h("button", { type: "button", class: cls || "" }, ic ? icon(ic) : null, label);
    wire(btn, label, fn);
    return btn;
  }
  // iconAct is act with an icon and a tooltip instead of a text label.
  function iconAct(name, title, fn, cls) {
    const btn = h("button", { type: "button", class: "icon " + (cls || ""), title: title, "aria-label": title }, icon(name));
    wire(btn, title, fn);
    return btn;
  }
  function iconButton(name, title, fn, cls) {
    return h("button", { type: "button", class: "icon " + (cls || ""), title: title, "aria-label": title, onclick: fn }, icon(name));
  }
  function wire(btn, label, fn) {
    btn.addEventListener("click", async function (ev) {
      ev.stopPropagation();
      btn.disabled = true;
      try { await fn(); } catch (e) { toast(label + ": " + e.message); }
      btn.disabled = false;
      await refresh(true);
    });
  }

  // ---------- formatting ----------
  function when(unix) { return unix ? new Date(unix * 1000).toLocaleString() : "-"; }
  function ago(unix) {
    if (!unix) return "never";
    const s = Math.max(0, Math.round(Date.now() / 1000 - unix));
    if (s < 60) return s + " s ago";
    if (s < 3600) return Math.floor(s / 60) + " min ago";
    if (s < 86400) return Math.floor(s / 3600) + " h ago";
    return Math.floor(s / 86400) + " d ago";
  }
  function remaining(unix) {
    const s = unix - Math.round(Date.now() / 1000);
    if (s <= 0) return "expired";
    if (s < 3600) return Math.floor(s / 60) + " min " + (s % 60) + " s";
    if (s < 172800) return Math.floor(s / 3600) + " h " + Math.floor((s % 3600) / 60) + " min";
    return Math.floor(s / 86400) + " d";
  }
  function bytes(n) {
    if (n < 1024) return n + " B";
    if (n < 1048576) return (n / 1024).toFixed(1) + " KiB";
    return (n / 1048576).toFixed(1) + " MiB";
  }
  function seen(unix) { return h("span", { class: "ago", "data-at": String(unix || 0) }, ago(unix)); }
  function badge(status) { return h("span", { class: "badge " + status }, status); }
  function lease(until) { return h("span", { class: "lease", "data-until": String(until) }, remaining(until)); }

  // A submission is a signed envelope whose payload is base64 of UTF-8 JSON.
  // The node checked the signature when it took the envelope in; this only
  // reads it for display.
  function openEnvelope(env) {
    try {
      const bin = atob(env.payload);
      const raw = Uint8Array.from(bin, function (c) { return c.charCodeAt(0); });
      return JSON.parse(new TextDecoder().decode(raw));
    } catch (e) { return null; }
  }

  // ---------- state ----------
  const S = { status: null, peers: [], tasks: [], jobs: [], receipts: [], stale: [], events: [] };
  const ui = { filter: "active", tab: "given", open: {}, rejecting: {}, page: {}, size: 25 };
  const SIZE_KEY = "imece-dashboard-page-size";
  const SIZES = [10, 25, 50, 100];
  try { const n = Number(localStorage.getItem(SIZE_KEY)); if (SIZES.includes(n)) ui.size = n; } catch (e) { /* the default */ }
  let lastEvent = 0;
  const MAX_EVENTS = 5000; // the newest ones the page keeps
  let lastShown = "";

  function nameOf(key) {
    if (S.status && key === S.status.key) return S.status.name + " (this node)";
    const p = S.peers.find(function (x) { return x.node_key === key; });
    return p ? p.name : (key ? key.slice(0, 8) + "…" : "nobody");
  }

  async function refresh(force) {
    if (!token) return;
    try {
      const get = function (p) { return api("GET", p); };
      const r = await Promise.all([get("/status"), get("/peers"), get("/tasks"), get("/jobs"),
        get("/receipts"), get("/stale")]);
      const shown = JSON.stringify(r);
      S.status = r[0]; S.peers = r[1] || []; S.tasks = r[2] || []; S.jobs = r[3] || [];
      S.receipts = r[4] || []; S.stale = r[5] || [];
      if (force || shown !== lastShown) { lastShown = shown; render(); }
      setNote("");
    } catch (e) {
      setNote(e.status === 401 ? "The token is no longer valid. Open imece again (imece app)."
        : "Cannot reach the node: " + e.message);
    }
  }

  // ---------- header: node and peers ----------
  const CONN = { direct: ["ok", "direct", "connected directly"], relayed: ["warn", "relayed", "met through a relay; no direct path yet"] };
  const OFF = ["idle", "offline", "not connected"];
  function connOf(p) { return CONN[p.conn] || OFF; }

  // The node card: who this node is, and its peers at a glance.
  function viewNodeCard() {
    const st = S.status;
    const n = { direct: 0, relayed: 0, offline: 0 };
    S.peers.forEach(function (p) { n[connOf(p)[1]]++; });
    const part = function (cls, count, label) { return count ? h("span", { class: "part" }, h("span", { class: "dot " + cls }), count + " " + label) : null; };
    return h("section", { class: "card" },
      h("div", { class: "card-head" }, h("span", { class: "title" }, "This node"), h("span", { class: "grow" }),
        h("a", { class: "link-sm", href: "/", title: "Start, stop, secret" }, "Node settings")),
      h("div", { class: "card-body" }, h("dl", { class: "kv" },
        h("dt", null, "Fingerprint"), h("dd", { class: "mono", title: st.fingerprint }, st.fingerprint),
        h("dt", { title: "The network's id (derived from its secret; showing it lets no one in)" }, "Network"), h("dd", { class: "mono", title: st.network }, st.network),
        h("dt", null, "Peers"), h("dd", null, h("button", { type: "button", class: "peers", title: "Show the peers", onclick: function () { showTab("peers"); } },
          S.peers.length === 0 ? h("span", { class: "muted" }, "none yet") :
            h("span", { class: "parts" }, part("ok", n.direct, "direct"), part("warn", n.relayed, "relayed"), part("idle", n.offline, "offline")))))));
  }

  // ---------- paging and search ----------
  // paged cuts one page out of a list that is already filtered and sorted.
  function paged(key, items) {
    const pages = Math.max(1, Math.ceil(items.length / ui.size));
    const p = Math.min(Math.max(1, ui.page[key] || 1), pages);
    ui.page[key] = p;
    return { rows: items.slice((p - 1) * ui.size, p * ui.size), bar: pagerBar(key, p, pages, items.length) };
  }

  function pagerBar(key, p, pages, total) {
    if (total <= SIZES[0]) return null;
    const go = function (n) { return function () { ui.page[key] = n; render(); }; };
    const nav = function (name, title, n, off) {
      const b = iconButton(name, title, go(n));
      b.disabled = off;
      return b;
    };
    const size = h("select", { onchange: function (e) {
      ui.size = Number(e.target.value);
      try { localStorage.setItem(SIZE_KEY, String(ui.size)); } catch (err) { /* this page only */ }
      ui.page = {};
      render();
    } }, SIZES.map(function (n) { return h("option", { value: String(n), selected: n === ui.size }, String(n)); }));
    const from = (p - 1) * ui.size + 1;
    return h("div", { class: "pager" },
      h("span", { class: "muted" }, from + "–" + Math.min(total, p * ui.size) + " of " + total),
      h("span", { class: "grow" }),
      h("label", { class: "inline muted" }, "per page", size),
      h("span", { class: "acts" },
        nav("first", "First page", 1, p === 1), nav("left", "Previous page", p - 1, p === 1),
        h("span", { class: "page-no" }, p + " / " + pages),
        nav("chevron", "Next page", p + 1, p === pages), nav("last", "Last page", pages, p === pages)));
  }

  // A search field is built once and kept, so typing in it is never lost when
  // the list is drawn again.
  function searchField(key, placeholder) {
    const el = h("input", { type: "search", class: "search", placeholder: placeholder, "aria-label": placeholder });
    el.addEventListener("input", function () { ui.page[key] = 1; render(); });
    return h("label", { class: "search-box", title: "Press / to search" }, icon("search"), el, h("kbd", null, "/"));
  }
  // Every word of the query must be in one of the fields (case ignored).
  function matches(q, fields) {
    const words = q.trim().toLowerCase().split(/\s+/).filter(Boolean);
    if (words.length === 0) return true;
    const hay = fields.filter(Boolean).join("\n").toLowerCase();
    return words.every(function (w) { return hay.includes(w); });
  }
  function queryOf(box) { return box.querySelector("input").value; }

  // ---------- peers ----------
  const CONN_RANK = { direct: 0, relayed: 1, offline: 2 };
  function viewPeers() {
    if (S.peers.length === 0) return h("p", { class: "empty" }, "No peers yet. Use “Members” → “Add a member”.");
    const me = S.status.key;
    const work = {};
    const of = function (k) { return work[k] || (work[k] = { holds: 0, given: 0, done: 0 }); };
    S.tasks.forEach(function (t) {
      if (t.claimed_by && ["running", "blocked", "submitted"].includes(t.status)) of(t.claimed_by).holds++;
    });
    S.receipts.forEach(function (r) {
      if (r.owner === me && r.worker !== me) of(r.worker).given++;
      if (r.worker === me && r.owner !== me) of(r.owner).done++;
    });
    const q = queryOf(peerSearch);
    const peers = S.peers.filter(function (p) {
      return matches(q, [p.name, p.fingerprint, p.node_key, connOf(p)[1], (p.addrs || []).join(" "), p.last_error]);
    }).sort(function (a, b) {
      return CONN_RANK[connOf(a)[1]] - CONN_RANK[connOf(b)[1]] || (b.last_seen || 0) - (a.last_seen || 0) ||
        (a.name || "").localeCompare(b.name || "");
    });
    const pg = paged("peers", peers);
    return h("div", null,
      h("div", { class: "bar" }, h("span", { class: "muted" }, (q.trim() ? peers.length + " of " : "") + S.peers.length + " peers"), peerSearch),
      peers.length === 0 ? h("p", { class: "empty" }, "No peer matches the search.") :
        h("div", { class: "scroll" }, h("table", { class: "grid" },
          h("thead", null, h("tr", null, h("th", null, "State"), h("th", null, "Name"), h("th", null, "Fingerprint"),
            h("th", null, "Last seen"), h("th", { title: "Tasks of this node they hold now" }, "Holding"),
            h("th", { title: "Accepted work they did for this node" }, "Done for me"),
            h("th", { title: "Accepted work this node did for them" }, "Done for them"),
            h("th", null, "Addresses"), h("th", null, "Last error"))),
          h("tbody", null, pg.rows.map(function (p) {
            const c = connOf(p);
            const w = work[p.node_key] || { holds: 0, given: 0, done: 0 };
            const addrs = p.addrs || [];
            return h("tr", null,
              h("td", { title: c[2] }, h("span", { class: "state" }, h("span", { class: "dot " + c[0] }), c[1])),
              h("td", { class: "c-title", title: p.name || "" }, p.name || h("span", { class: "muted" }, "(no name yet)")),
              h("td", { class: "mono", title: p.node_key }, p.fingerprint),
              h("td", { class: "muted", title: when(p.last_seen) }, seen(p.last_seen)),
              h("td", null, w.holds || ""), h("td", null, w.given || ""), h("td", null, w.done || ""),
              h("td", { class: "c-prog mono muted", title: addrs.join("\n") }, addrs.length ? addrs[0] + (addrs.length > 1 ? " +" + (addrs.length - 1) : "") : ""),
              h("td", { class: "c-prog err", title: p.last_error || "" }, p.last_error || ""));
          })))),
      pg.bar);
  }

  // ---------- work I give ----------
  const RANK = { submitted: 0, blocked: 1, running: 2, open: 3 };
  function staleOf(id) { return S.stale.filter(function (s) { return s.task_id === id; }); }
  function needsYou(t) { return t.status === "submitted" || t.status === "blocked"; }

  // taskId is given for the task's current result only: its files can be
  // shown and saved (a result kept aside is not served).
  function viewSubmission(env, taskId) {
    const sub = openEnvelope(env);
    if (!sub) return h("p", { class: "err" }, "The stored result cannot be read.");
    const eff = sub.effort || {};
    const effort = (eff.seconds || eff.tokens) ? "; effort " + (eff.seconds || 0) + " s, " + (eff.tokens || 0) + " tokens" : "";
    return h("div", null,
      h("div", { class: "muted" }, "result of attempt " + sub.attempt + " by " + nameOf(sub.worker_key) + ", " + ago(sub.submitted_at) + effort),
      h("pre", null, sub.summary),
      (sub.outputs || []).filter(function (o) { return !taskId || o.name !== "result.bundle"; }).map(function (o) {
        if (!taskId) return h("div", { class: "mono" }, o.name + " (" + bytes(o.size) + ")");
        return outputRow(taskId, o);
      }),
      (sub.outputs || []).some(function (o) { return o.name === "result.bundle"; })
        ? h("div", { class: "muted" }, "The code comes back as commits: your agent brings them with imece_fetch.") : null);
  }

  // ---------- output files: preview and save ----------
  // A file is read with the token, so it is fetched into a blob, never opened
  // by its address. The node sends only text, images, audio, video and PDF
  // with their own type; any other file can only be saved. A preview element
  // is made once and kept, so a refresh of the page does not reload it (or
  // stop a video).
  const PREVIEW_MAX_TEXT = 256 * 1024;
  const previews = {}; // key -> {el} or {loading} or {error}
  function outputUrl(taskId, name) {
    return API + "/tasks/" + encodeURIComponent(taskId) + "/output?name=" + encodeURIComponent(name);
  }
  async function outputBlob(taskId, name) {
    const resp = await fetch(outputUrl(taskId, name), { cache: "no-store", headers: authHeaders() });
    if (!resp.ok) {
      let msg = resp.statusText || "request failed";
      try { msg = (await resp.json()).error || msg; } catch (e) { /* not JSON */ }
      throw new Error(msg);
    }
    return resp.blob();
  }
  function previewKind(name) {
    const ext = (name.split(".").pop() || "").toLowerCase();
    if (["png", "jpg", "jpeg", "gif", "webp"].includes(ext)) return "image";
    if (["mp4", "m4v", "webm", "mov"].includes(ext)) return "video";
    if (["mp3", "wav"].includes(ext)) return "audio";
    if (ext === "pdf") return "pdf";
    if (["txt", "log", "md", "json", "xml", "csv", "tsv", "yaml", "yml", "diff", "patch", "out", "trx"].includes(ext)) return "text";
    return "";
  }
  async function loadPreview(key, taskId, o) {
    previews[key] = { loading: true };
    render();
    try {
      const blob = await outputBlob(taskId, o.name);
      const kind = previewKind(o.name);
      let el;
      if (kind === "text") {
        const text = await blob.slice(0, PREVIEW_MAX_TEXT).text();
        el = h("pre", { class: "preview-text" }, text, blob.size > PREVIEW_MAX_TEXT ? "\n… (" + bytes(blob.size - PREVIEW_MAX_TEXT) + " more: save the file to see it all)" : "");
      } else {
        const src = URL.createObjectURL(blob);
        if (kind === "image") el = h("img", { class: "preview-media", src: src, alt: o.name });
        else if (kind === "video") el = h("video", { class: "preview-media", src: src, controls: true });
        else if (kind === "audio") el = h("audio", { src: src, controls: true });
        else el = h("iframe", { class: "preview-pdf", src: src, title: o.name });
      }
      previews[key] = { el: el };
    } catch (e) {
      previews[key] = { error: e.message };
    }
    render();
  }
  async function saveOutput(taskId, name) {
    const blob = await outputBlob(taskId, name);
    const url = URL.createObjectURL(blob);
    const a = h("a", { href: url, download: name.split("/").pop() });
    document.body.append(a);
    a.click();
    a.remove();
    setTimeout(function () { URL.revokeObjectURL(url); }, 60000);
  }
  function outputRow(taskId, o) {
    const key = taskId + "\u0000" + o.name;
    const p = previews[key];
    const kind = previewKind(o.name);
    const acts = [];
    if (kind) {
      acts.push(iconButton(p && p.el ? "eyeOff" : "eye", p && p.el ? "Hide the preview" : "Show the file", function (ev) {
        ev.stopPropagation();
        if (p && p.el) {
          const src = p.el.getAttribute("src");
          if (src) URL.revokeObjectURL(src);
          delete previews[key];
          render();
        } else if (!p || !p.loading) {
          loadPreview(key, taskId, o);
        }
      }));
    }
    acts.push(iconAct("download", "Save the file", function () { return saveOutput(taskId, o.name); }));
    return h("div", { class: "output" },
      h("div", { class: "output-row" }, h("span", { class: "mono" }, o.name + " (" + bytes(o.size) + ")"), h("span", { class: "acts" }, acts)),
      p && p.loading ? h("div", { class: "muted" }, "Loading…") : null,
      p && p.error ? h("div", { class: "err" }, p.error) : null,
      p && p.el ? p.el : null);
  }

  // The icons in the row; whatever needs a text field opens the detail panel.
  function rowActions(t) {
    const path = "/tasks/" + encodeURIComponent(t.id);
    const open = function (key) { ui.open[t.id] = true; ui[key][t.id] = true; render(); };
    const out = [];
    if (t.status === "submitted") {
      out.push(iconAct("check", "Accept the result", function () { return api("POST", path + "/accept"); }, "ok"),
        iconButton("undo", "Send back with a reason…", function () { open("rejecting"); }));
    }
    if (t.status === "blocked") {
      out.push(iconButton("reopen", "Answer the question and reopen…", function () { open("rejecting"); }));
    }
    if (t.status === "cancelled") {
      out.push(iconAct("reopen", "Reopen the task", function () { return api("POST", path + "/reopen", {}); }));
    }
    if (t.status !== "accepted" && t.status !== "cancelled") {
      out.push(iconAct("cancel", "Cancel the task", async function () {
        if (!window.confirm("Cancel \"" + t.title + "\"?")) return;
        await api("POST", path + "/cancel");
      }, "danger"));
    }
    return h("span", { class: "acts" }, out);
  }

  // The panel under an open row: text, progress, result and the forms.
  function detailPanel(t) {
    const path = "/tasks/" + encodeURIComponent(t.id);
    const parts = [];
    if (t.status === "blocked" && t.question) parts.push(h("p", null, h("strong", null, "Question: "), t.question));
    if (t.note) parts.push(h("p", null, h("strong", null, "Progress: "), t.note));
    if (t.feedback) parts.push(h("p", { class: "muted" }, "Last feedback: " + t.feedback));
    if (t.body) parts.push(h("details", { open: true }, h("summary", null, "Task text"), h("pre", null, t.body)));
    if ((t.status === "submitted" || t.status === "accepted") && t.submission) parts.push(viewSubmission(t.submission, t.id));
    staleOf(t.id).forEach(function (s) {
      parts.push(h("div", { class: "aside" },
        h("div", { class: "muted" }, "A late or rejected result of " + nameOf(s.worker) + " is kept aside."),
        viewSubmission(s.submission),
        h("div", { class: "actions" }, iconAct("download", "Adopt this result", function () { return api("POST", "/stale/" + s.id + "/adopt"); }))));
    });
    if (ui.rejecting[t.id] && t.status === "submitted") {
      const key = "reject:" + t.id;
      const reason = draft(key, h("textarea", { placeholder: "Why is this not good enough? The next worker sees it." }));
      parts.push(h("div", { class: "form" }, reason, h("div", { class: "actions" },
        act("Send back", async function () {
          if (!reason.value.trim()) throw new Error("a reason is required");
          await api("POST", path + "/reject", { reason: reason.value });
          delete drafts[key]; delete ui.rejecting[t.id];
        }, "danger"),
        h("button", { type: "button", onclick: function () { delete ui.rejecting[t.id]; render(); } }, "Back"))));
    }
    if (ui.rejecting[t.id] && t.status === "blocked") {
      const key = "reopen:" + t.id;
      const body = draft(key, h("textarea", { rows: 4 }));
      if (drafts[key] === undefined) body.value = t.body;
      parts.push(h("div", { class: "form" }, h("label", null, "Text for the reopened task", body), h("div", { class: "actions" },
        act("Reopen", async function () {
          await api("POST", path + "/reopen", { body: body.value });
          delete drafts[key]; delete ui.rejecting[t.id];
        }, "primary"),
        h("button", { type: "button", onclick: function () { delete ui.rejecting[t.id]; render(); } }, "Back"))));
    }
    if (parts.length === 0) parts.push(h("p", { class: "muted" }, "Nothing more to show."));
    return h("div", { class: "detail" }, parts);
  }

  function taskRows(t) {
    const held = t.claimed_by && ["running", "blocked", "submitted"].includes(t.status);
    const open = !!ui.open[t.id];
    const toggle = function () { ui.open[t.id] = !open; if (open) delete ui.rejecting[t.id]; render(); };
    const progress = t.status === "running" && t.lease_until
      ? h("span", null, t.note ? t.note + " · " : "", "lease ", lease(t.lease_until))
      : (t.status === "blocked" && t.question ? t.question : (t.note || ""));
    const row = h("tr", { class: "row-main" + (needsYou(t) ? " attn" : ""), onclick: toggle },
      h("td", { class: "c-tog" }, h("span", { class: "tog" + (open ? " open" : "") }, icon("chevron"))),
      h("td", null, badge(t.status)),
      h("td", { class: "c-title", title: t.title }, t.title, " ", h("span", { class: "mono muted" }, t.id)),
      h("td", { class: "c-who" }, held ? nameOf(t.claimed_by) : ""),
      h("td", { class: "c-prog muted", title: t.note || t.question || "" }, progress),
      h("td", { class: "c-when muted" }, ago(t.updated_at)),
      h("td", { class: "c-act" }, rowActions(t)));
    const rows = [row];
    if (open) rows.push(h("tr", { class: "row-detail" }, h("td", { colSpan: 7 }, detailPanel(t))));
    return rows;
  }

  function taskFields(t) {
    return [t.title, t.id, t.status, (t.tags || []).join(" "), t.body, t.note, t.question, t.feedback, t.claimed_by ? nameOf(t.claimed_by) : ""];
  }

  function viewGiven() {
    const all = ui.filter === "all";
    const q = queryOf(givenSearch);
    const shown = S.tasks.filter(function (t) { return all || (t.status !== "accepted" && t.status !== "cancelled"); });
    const tasks = shown.filter(function (t) { return matches(q, taskFields(t)); })
      .map(function (t, i) { return { t: t, i: i }; })
      .sort(function (a, b) {
        const ra = RANK[a.t.status] === undefined ? 4 : RANK[a.t.status];
        const rb = RANK[b.t.status] === undefined ? 4 : RANK[b.t.status];
        return ra - rb || a.i - b.i;
      }).map(function (x) { return x.t; });
    const seg = function (value, label) {
      return h("button", { type: "button", "aria-pressed": String(ui.filter === value), onclick: function () { ui.filter = value; ui.page.given = 1; render(); } }, label);
    };
    const pick = h("span", { class: "seg", role: "group", "aria-label": "Show" }, seg("active", "Active"), seg("all", "All"));
    const searching = !!q.trim();
    const pg = paged("given", tasks);
    let empty = "Nothing here. Use “Post task” to give out work.";
    if (searching) empty = all ? "No task matches the search." : "No active task matches the search. Choose “All” to search finished tasks too.";
    return h("div", null,
      h("div", { class: "bar" },
        h("span", { class: "muted" }, (searching ? tasks.length + " of " : "") + shown.length + (all ? " tasks" : " active")),
        h("span", { class: "tools" }, givenSearch, pick)),
      tasks.length === 0 ? h("p", { class: "empty" }, empty) :
        h("div", { class: "scroll" }, h("table", { class: "grid" },
          h("thead", null, h("tr", null, h("th", { class: "c-tog" }), h("th", null, "Status"), h("th", null, "Task"),
            h("th", { class: "c-who" }, "Held by"), h("th", { class: "c-prog" }, "Progress"), h("th", { class: "c-when" }, "Updated"),
            h("th", { class: "c-act" }))),
          h("tbody", null, pg.rows.map(taskRows)))),
      pg.bar);
  }

  // ---------- the other tabs ----------
  function viewTaken() {
    if (S.jobs.length === 0) return h("p", { class: "empty" }, "No jobs yet.");
    const q = queryOf(takenSearch);
    const jobs = S.jobs.filter(function (j) {
      const t = j.grant.task;
      return matches(q, [t.title, t.id, j.status, (t.tags || []).join(" "), t.body, j.feedback, nameOf(j.owner)]);
    });
    const pg = paged("taken", jobs);
    return h("div", null,
      h("div", { class: "bar" }, h("span", { class: "muted" }, (q.trim() ? jobs.length + " of " : "") + S.jobs.length + " jobs"), takenSearch),
      jobs.length === 0 ? h("p", { class: "empty" }, "No job matches the search.") :
        h("div", { class: "scroll" }, h("table", { class: "grid" },
          h("thead", null, h("tr", null, h("th", null, "Status"), h("th", null, "Task"), h("th", null, "From"), h("th", null, "Feedback"), h("th", null, "Updated"))),
          h("tbody", null, pg.rows.map(function (j) {
            const t = j.grant.task;
            return h("tr", null, h("td", null, badge(j.status)),
              h("td", { class: "c-title", title: t.title }, t.title, " ", h("span", { class: "mono muted" }, t.id)),
              h("td", null, nameOf(j.owner)), h("td", { class: "c-prog muted", title: j.feedback || "" }, j.feedback || ""),
              h("td", { class: "muted" }, ago(j.updated_at)));
          })))),
      pg.bar);
  }

  // The totals per peer are on the Peers tab.
  function viewReceipts() {
    if (S.receipts.length === 0) return h("p", { class: "empty" }, "No accepted work yet.");
    const me = S.status.key;
    const pg = paged("receipts", S.receipts);
    return h("div", null,
      h("div", { class: "bar" }, h("span", { class: "muted" }, S.receipts.length + " receipts"),
        h("button", { type: "button", class: "link", onclick: function () { showTab("peers"); } }, "Totals per peer")),
      h("div", { class: "scroll" }, h("table", { class: "grid" },
        h("thead", null, h("tr", null, h("th", null, "When"), h("th", null, "Task"), h("th", null, "Owner"), h("th", null, "Worker"))),
        h("tbody", null, pg.rows.map(function (r) {
          return h("tr", null, h("td", { class: "muted" }, when(r.at)), h("td", { class: "mono" }, r.task_id),
            h("td", null, r.owner === me ? h("strong", null, nameOf(r.owner)) : nameOf(r.owner)),
            h("td", null, r.worker === me ? h("strong", null, nameOf(r.worker)) : nameOf(r.worker)));
        })))),
      pg.bar);
  }

  function visibleEvents() {
    const cleared = (S.status && S.status.events_cleared) || 0;
    return S.events.filter(function (e) { return e.id > cleared; });
  }

  function viewEvents() {
    const evs = visibleEvents().reverse();
    if (evs.length === 0) return h("p", { class: "empty" }, "Nothing has happened since the events were last cleared.");
    const pg = paged("events", evs);
    return h("div", null,
      h("div", { class: "bar" },
        h("span", { class: "muted" }, evs.length + " events" + (evs.length >= MAX_EVENTS ? " (the newest " + MAX_EVENTS + ")" : "")),
        act("Clear", async function () {
          if (!window.confirm("Clear the " + evs.length + " events from the dashboard? Agents still see the history of each task.")) return;
          const r = await api("POST", "/events/clear");
          S.status.events_cleared = r.through;
          S.events = S.events.filter(function (e) { return e.id > r.through; });
          ui.page.events = 1;
        }, "danger", "trash")),
      h("div", { class: "scroll" }, h("table", { class: "grid" },
        h("thead", null, h("tr", null, h("th", null, "When"), h("th", null, "Event"), h("th", null, "Task"), h("th", null, "Peer"), h("th", null, "Detail"))),
        h("tbody", null, pg.rows.map(function (e) {
          return h("tr", null, h("td", { class: "muted" }, when(e.at)), h("td", null, h("strong", null, e.kind)),
            h("td", { class: "mono" }, e.task || ""), h("td", null, e.peer ? nameOf(e.peer) : ""), h("td", { class: "c-prog muted", title: e.detail || "" }, e.detail || ""));
        })))),
      pg.bar);
  }

  // ---------- dialogs ----------
  function dialog(title, onClose) {
    const body = h("div", { class: "modal-body" });
    const dlg = h("dialog", { class: "modal" },
      h("div", { class: "modal-head" }, h("h2", null, title), iconButton("x", "Close", function () { dlg.close(); })), body);
    dlg.addEventListener("click", function (e) { if (e.target === dlg) dlg.close(); }); // the backdrop
    dlg.addEventListener("close", function () { if (onClose) onClose(); });
    return { dlg: dlg, body: body };
  }

  // A branch name from a title: plain letters and digits, as a card's branch
  // must be (gitx.CheckBranch).
  function slug(text) {
    const s = text.normalize("NFD").replace(/[\u0300-\u036f]/g, "").replace(/ı/g, "i").toLowerCase()
      .replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, "").slice(0, 40).replace(/-+$/, "");
    return s || String(Date.now());
  }
  // A file name the node takes (blob.ValidName): no path, no characters that
  // a system refuses.
  function inputName(name) {
    return name.replace(/[\u0000-\u001f\u007f\\/:<>"|?*]/g, "_").replace(/[. ]+$/, "_") || "file";
  }
  async function upload(file) {
    const resp = await fetch(API + "/inputs/upload?name=" + encodeURIComponent(inputName(file.name)), {
      method: "POST", cache: "no-store", headers: authHeaders({ "Content-Type": "application/octet-stream" }), body: file,
    });
    const data = await resp.json().catch(function () { return null; });
    if (!resp.ok) throw new Error(file.name + ": " + ((data && data.error) || resp.statusText));
    return data;
  }

  // The post form is built once, so a refresh never clears what is being typed.
  // With "report", the node adds fixed steps to the text: the worker checks
  // its own work and sends evidence back, for a person who cannot check code
  // (the same card /imece-report makes). A repository is named by its URL
  // only and pinned by the worker (tip), so this machine needs no git.
  function buildPostDialog() {
    const d = dialog("Post a task");
    const title = h("input", { type: "text", placeholder: "Title" });
    const body = h("textarea", { placeholder: "What to do, or what is wrong: where, the steps that show it, what you expect" });
    const report = h("input", { type: "checkbox", checked: true });
    const url = h("input", { type: "text", placeholder: "https://github.com/team/game.git (optional)" });
    const from = h("input", { type: "text", placeholder: "the default branch" });
    const push = h("input", { type: "text" });
    const files = h("input", { type: "file", multiple: true });
    const tags = h("input", { type: "text", placeholder: "tags, comma separated (for example unity)" });
    const priority = h("input", { type: "number", value: "0" });
    const sub = h("input", { type: "checkbox" });
    const pushName = function () { return push.value.trim() || ("imece/" + (report.checked ? "report-" : "") + slug(title.value)); };
    const hint = function () { push.placeholder = title.value.trim() ? pushName() : "a new branch, from the title"; };
    title.addEventListener("input", hint);
    report.addEventListener("change", hint);
    hint();
    d.body.append(
      h("label", null, "Title", title), h("label", null, "Text", body),
      h("label", { class: "inline" }, report, "The worker checks the work itself and sends evidence"),
      h("p", { class: "muted hint" }, "For people who cannot check code: the worker runs the checks, sends test output, logs or screenshots, and opens a pull request if it may."),
      h("fieldset", null, h("legend", null, "Repository"),
        h("label", null, "URL", url), h("label", null, "Start from branch", from), h("label", null, "Push the work to the new branch", push),
        h("p", { class: "muted hint" }, "The worker clones it with its own access; this machine needs no git.")),
      h("label", null, "Files (screenshots, videos, logs)", files),
      h("label", null, "Tags", tags), h("label", null, "Priority", priority), h("label", { class: "inline" }, sub, "Allow subtasks"),
      h("div", { class: "actions" }, act("Post", async function () {
        if (!title.value.trim()) throw new Error("a title is required");
        const inputs = [];
        for (const f of Array.from(files.files || [])) inputs.push(await upload(f));
        const req = {
          title: title.value.trim(), body: body.value, report: report.checked, inputs: inputs,
          tags: tags.value.split(",").map(function (s) { return s.trim(); }).filter(Boolean),
          priority: Number(priority.value) || 0, allow_subtasks: sub.checked,
        };
        if (url.value.trim()) req.repo = { url: url.value.trim(), tip: true, base: from.value.trim(), branch: pushName(), scope: "snapshot" };
        const t = await api("POST", "/tasks", req);
        title.value = ""; body.value = ""; tags.value = ""; sub.checked = false; push.value = ""; files.value = "";
        hint();
        d.dlg.close();
        toastOk("Posted task " + t.id);
      }, "primary")));
    d.focus = title;
    return d;
  }

  // Adding a member happens on the terminals: the secret is never shown here,
  // because agents that read untrusted task text can reach this page's API.
  function viewAddMember() {
    return h("div", null,
      h("p", null, "Whoever holds the network's secret is a member. To add a machine:"),
      h("ol", null,
        h("li", null, "On this machine, in a terminal: ", h("code", null, "imece secret")),
        h("li", null, "Give the secret to the new member over a channel you trust."),
        h("li", null, "On the new machine: ", h("code", null, "imece join"), " and paste it, then ", h("code", null, "imece node"), ".")),
      h("p", { class: "muted" }, "It finds the others through the public IPFS network by itself. To shut a member out, " +
        "make a new secret with ", h("code", null, "imece secret --new"), " and give it to everyone who stays."));
  }

  // ---------- page ----------
  const header = { name: h("span", { class: "who" }, ""), title: h("h1", null, ""), sub: h("div", { class: "sub" }),
    live: h("span", { class: "live", role: "status" }, h("span", { class: "dot" }), "connecting…"), agentDot: h("span", { class: "dot", hidden: true }) };
  let postDlg = null;
  let addDlg = null;
  let menu = null;
  let tabsEl = null;
  let nodeCard = null;
  let panel = null;
  let renderPending = false;
  let menuButton = null;

  const TABS = [["given", "Work I give"], ["taken", "Work I take"], ["peers", "Peers"], ["receipts", "Receipts"], ["events", "Events"]];
  const VIEWS = { given: viewGiven, taken: viewTaken, peers: viewPeers, receipts: viewReceipts, events: viewEvents };
  const givenSearch = searchField("given", "Search: title, id, tag, text, worker");
  const takenSearch = searchField("taken", "Search: title, id, tag, text, owner");
  const peerSearch = searchField("peers", "Search: name, fingerprint, address");

  // The tab is in the address (#peers), so a tab can be bookmarked and opened again.
  function showTab(id) {
    if (!VIEWS[id]) return;
    ui.tab = id;
    history.replaceState(null, "", location.pathname + location.search + "#" + id);
    render();
  }

  // A form field (not a search field) that has the focus stops the redraw.
  function typing(root) {
    const a = document.activeElement;
    return !!a && root.contains(a) && (a.tagName === "INPUT" || a.tagName === "TEXTAREA") && !a.classList.contains("search");
  }

  function tabLabel(id, label) {
    const n = { given: S.tasks.filter(needsYou).length, taken: S.jobs.filter(function (j) { return j.status === "outbox"; }).length }[id] || 0;
    const count = { given: S.tasks.filter(function (t) { return t.status !== "accepted" && t.status !== "cancelled"; }).length,
      taken: S.jobs.length, peers: S.peers.length, receipts: S.receipts.length, events: visibleEvents().length }[id];
    return h("button", { type: "button", role: "tab", class: "tab" + (ui.tab === id ? " on" : ""), "aria-selected": ui.tab === id,
      onclick: function () { showTab(id); } },
      label, count !== undefined ? h("span", { class: "count" }, count) : null,
      n ? h("span", { class: "count attn", title: id === "given" ? "waiting for you" : "results waiting to be delivered" }, n + (id === "given" ? " to review" : " queued")) : null);
  }

  // The Members menu: each entry opens its own dialog.
  function menuItems() {
    const entry = function (ic, title, note, dlg) {
      return h("button", { type: "button", role: "menuitem", class: "menu-item", onclick: function () {
        closeMenu();
        dlg.dlg.showModal();
      } }, icon(ic), h("span", null, h("span", { class: "menu-title" }, title), h("small", { class: "muted" }, note)));
    };
    return [entry("userPlus", "Add a member", "How a machine joins this network", addDlg)];
  }

  function closeMenu() {
    menu.hidden = true;
    menuButton.setAttribute("aria-expanded", "false");
  }

  function render() {
    if (!S.status) return;
    header.name.textContent = S.status.name;
    header.title.textContent = S.status.name;
    header.sub.replaceChildren(
      h("span", null, "Network ", h("span", { class: "mono", title: S.status.network }, S.status.network)),
      h("span", null, S.peers.length + (S.peers.length === 1 ? " peer" : " peers")));
    document.title = "imece · " + S.status.name;
    if (typing(document.getElementById("main"))) { renderPending = true; return; } // drawn once the field is left
    renderPending = false;
    nodeCard.replaceChildren(viewNodeCard());
    tabsEl.replaceChildren.apply(tabsEl, TABS.map(function (t) { return tabLabel(t[0], t[1]); }));
    // Drawing the list again takes a focused search field out of the page for
    // a moment; give the focus and the cursor back.
    const a = document.activeElement;
    const keep = a && a.classList && a.classList.contains("search") ? [a, a.selectionStart, a.selectionEnd] : null;
    panel.replaceChildren(VIEWS[ui.tab]());
    if (keep && keep[0].isConnected && document.activeElement !== keep[0]) {
      keep[0].focus();
      try { keep[0].setSelectionRange(keep[1], keep[2]); } catch (e) { /* the cursor goes to the end */ }
    }
    menu.replaceChildren.apply(menu, menuItems());
  }

  function setNote(msg) {
    const n = document.getElementById("note");
    n.textContent = msg;
    n.hidden = !msg;
  }

  function setLive(on) {
    header.live.replaceChildren(h("span", { class: "dot " + (on ? "ok" : "warn") }), on ? "Live" : "Reconnecting…");
    header.live.className = "live" + (on ? " on" : "");
    header.live.title = on ? "Changes show as they happen" : "The page lost the node's stream and tries again";
  }

  // ---------- the agent of the app ----------
  // A bar under the header shows what the agent of the imece app does: its
  // state, the task, and its last log line. It has its own poll and touches
  // no field, so it stays live while the user types. Its text (task titles,
  // log lines) is text from other nodes and from the agent: text nodes only.
  const LAUNCHER = "/launcher/v1";
  const agentView = { bar: null, seq: 0, last: null, agent: null, busy: false, polling: false };

  function minutesSince(ms) {
    const m = Math.floor((Date.now() - ms) / 60000);
    return m < 1 ? "under a minute" : m === 1 ? "1 minute" : m + " minutes";
  }

  // The agent card: its state, the task, its last log line, and Start or Stop.
  function renderAgentBar() {
    const a = agentView.agent, bar = agentView.bar;
    const dotEl = header.agentDot;
    if (!a) { bar.hidden = true; dotEl.hidden = true; return; }
    bar.hidden = false;
    const whose = a.for === "worker" ? "the worker" : "this node";
    let dot = "idle", phase = "Stopped", cls = a.phase, now;
    if (a.phase === "working") {
      dot = "ok pulse"; phase = "Working";
      now = [h("strong", null, a.title), h("span", { class: "meta" }, " · task " + a.task + " · " + minutesSince(a.since) + " · " + a.tool_calls + " tool calls")];
    } else if (a.phase === "waiting") {
      dot = "warn"; phase = "Waiting";
      now = [h("span", null, "Waiting for a task for " + whose + "."), h("span", { class: "meta" }, " " + (a.done ? a.done + " handed back so far." : "None done yet."))];
    } else if (a.last_error) {
      dot = "bad"; phase = "Stopped"; cls = "failed";
      now = [h("span", { class: "err" }, a.last_error)];
    } else {
      now = [h("span", { class: "meta" }, "It does the tasks of " + whose + " when it runs." + (a.node_up ? "" : " Start the " + a.for + " first."))];
    }
    dotEl.hidden = false;
    dotEl.className = "dot " + dot;
    dotEl.title = "Agent: " + phase.toLowerCase();
    const acts = [];
    if (a.phase !== "stopped") {
      acts.push(h("button", { type: "button", class: "danger", disabled: agentView.busy, onclick: function () { agentAct("/agent/stop"); } }, "Stop"));
    } else if (a.node_up) {
      acts.push(h("button", { type: "button", class: "primary", disabled: agentView.busy, title: "Start with the settings on the Node page", onclick: function () {
        agentAct("/agent/start", { tags: a.tags_setting || "", agent: a.agent_setting || "", command: a.command_setting || "" });
      } }, "Start"));
    }
    acts.push(h("a", { class: "link-sm", href: "/agent" }, "Open the log →"));
    const body = [h("div", { class: "agent-now" }, now)];
    const e = agentView.last;
    if (e && a.phase !== "stopped") {
      body.push(h("div", { class: "agent-last k-" + e.kind, title: e.text },
        h("span", { class: "when" }, ago(Math.floor(e.time / 1000))), h("span", { class: "kind-tag k-" + e.kind }, e.kind),
        h("span", { class: "text" }, e.text.split("\n")[0])));
    }
    bar.className = "card agent-card " + cls;
    bar.replaceChildren(
      h("div", { class: "card-head" }, h("span", { class: "dot " + dot }), h("span", { class: "title" }, "Agent"), h("span", { class: "phase" }, phase),
        h("span", { class: "grow" }), acts),
      h("div", { class: "card-body" }, body));
  }

  async function agentAct(path, body) {
    agentView.busy = true;
    renderAgentBar();
    try { await api("POST", path, body === undefined ? {} : body, LAUNCHER); }
    catch (err) { toast(err.message); }
    agentView.busy = false;
    await pollAgent();
  }

  async function pollAgent() {
    if (agentView.polling || !token) return;
    agentView.polling = true;
    try {
      const r = await api("GET", "/agent/log?after=" + agentView.seq + "&limit=1", undefined, LAUNCHER);
      agentView.agent = r.agent;
      if (r.entries && r.entries.length) {
        agentView.last = r.entries[r.entries.length - 1];
        agentView.seq = agentView.last.seq;
      }
    } catch (err) { /* the dashboard's own refresh reports a lost connection */ }
    agentView.polling = false;
    renderAgentBar();
  }

  function build() {
    postDlg = buildPostDialog();
    addDlg = dialog("Add a member");
    addDlg.body.replaceChildren(viewAddMember());
    menu = h("div", { class: "menu", role: "menu", hidden: true });
    menuButton = h("button", { type: "button", "aria-haspopup": "menu", "aria-expanded": "false", onclick: function (e) {
      e.stopPropagation();
      menu.hidden = !menu.hidden;
      menuButton.setAttribute("aria-expanded", String(!menu.hidden));
    } }, icon("users"), "Members", icon("down"));
    nodeCard = h("div", { class: "node-slot" });
    agentView.bar = h("section", { class: "card agent-card", hidden: true, role: "status", "aria-live": "off" });
    tabsEl = h("div", { class: "tabs", role: "tablist" });
    panel = h("div", { class: "panel" });
    document.getElementById("app").replaceChildren(
      h("nav", { class: "nav" },
        h("a", { href: "/", class: "brand" }, h("span", { class: "logo", "aria-hidden": "true" }, "i"), "imece", header.name),
        h("div", { class: "links" },
          h("a", { href: "/", title: "Start, stop, secret" }, "Node"),
          h("a", { href: "/dashboard", class: "current", "aria-current": "page" }, "Dashboard"),
          h("a", { href: "/agent", title: "What the agent of this app does" }, header.agentDot, "Agent log")),
        h("div", { class: "end" }, header.live)),
      h("main", { id: "main" },
        h("p", { id: "note", class: "note err", hidden: true }),
        h("div", { class: "page-head" },
          h("div", null, header.title, header.sub),
          h("div", { class: "actions" },
            h("span", { class: "menu-wrap" }, menuButton, menu),
            h("button", { type: "button", class: "primary", onclick: function () { postDlg.dlg.showModal(); postDlg.focus.focus(); } }, icon("plus"), "Post task"))),
        h("div", { class: "overview" }, agentView.bar, nodeCard),
        h("section", { class: "card" }, tabsEl, panel)),
      h("div", { id: "toast", role: "status" }),
      postDlg.dlg, addDlg.dlg);
    // The menu closes on any click elsewhere and on Escape.
    document.addEventListener("click", function (e) { if (!menu.contains(e.target)) closeMenu(); });
    document.addEventListener("keydown", function (e) {
      if (e.key === "Escape") closeMenu();
      // "/" goes to the search field of the tab, as on many sites.
      const t = e.target;
      if (e.key === "/" && !e.metaKey && !e.ctrlKey && !(t && (t.tagName === "INPUT" || t.tagName === "TEXTAREA" || t.tagName === "SELECT"))) {
        const box = { given: givenSearch, taken: takenSearch, peers: peerSearch }[ui.tab];
        if (box && box.isConnected) { e.preventDefault(); box.querySelector("input").focus(); }
      }
    });
    // A render skipped while typing happens once the field is left.
    setInterval(function () { if (renderPending && S.status) render(); }, 2000);
  }

  // ---------- events and live updates ----------
  function addEvent(ev) {
    if (ev.id <= lastEvent) return;
    lastEvent = ev.id;
    S.events.push(ev);
    if (S.events.length > MAX_EVENTS) S.events.splice(0, S.events.length - MAX_EVENTS);
  }

  // Events cleared before the page opened are never loaded.
  async function loadEvents() {
    const st = await api("GET", "/status");
    lastEvent = Math.max(lastEvent, (st && st.events_cleared) || 0);
    for (;;) {
      const batch = await api("GET", "/events?after=" + lastEvent + "&limit=1000");
      if (!batch || batch.length === 0) return;
      batch.forEach(addEvent);
    }
  }

  let refreshTimer = 0;
  function scheduleRefresh() {
    clearTimeout(refreshTimer);
    refreshTimer = setTimeout(function () { refresh(true); }, 250);
  }

  function handleChunk(chunk) {
    const data = chunk.split("\n").filter(function (l) { return l.startsWith("data:"); })
      .map(function (l) { return l.slice(5).trim(); }).join("\n");
    if (!data) return;
    try { addEvent(JSON.parse(data)); } catch (e) { return; }
    scheduleRefresh();
  }

  const sleep = function (ms) { return new Promise(function (r) { setTimeout(r, ms); }); };

  // The stream uses fetch, not EventSource, because the token travels in a
  // header. It reconnects with a growing pause.
  async function stream() {
    let delay = 1000;
    for (;;) {
      try {
        const resp = await fetch(API + "/stream?after=" + lastEvent, { headers: authHeaders(), cache: "no-store" });
        if (resp.status === 401) { setNote("The token is no longer valid. Open imece again (imece app)."); return; }
        if (!resp.ok || !resp.body) throw new Error("stream answered " + resp.status);
        setLive(true);
        delay = 1000;
        await refresh(true);
        const reader = resp.body.getReader();
        const dec = new TextDecoder();
        let buf = "";
        for (;;) {
          const part = await reader.read();
          if (part.done) break;
          buf += dec.decode(part.value, { stream: true });
          let i = buf.indexOf("\n\n");
          while (i >= 0) { handleChunk(buf.slice(0, i)); buf = buf.slice(i + 2); i = buf.indexOf("\n\n"); }
        }
      } catch (e) { /* fall through to the pause */ }
      setLive(false);
      await sleep(delay);
      delay = Math.min(delay * 2, 15000);
    }
  }

  function tickLeases() {
    document.querySelectorAll(".lease").forEach(function (el) {
      el.textContent = remaining(Number(el.getAttribute("data-until")));
    });
    document.querySelectorAll(".ago").forEach(function (el) {
      el.textContent = ago(Number(el.getAttribute("data-at")));
    });
  }

  async function start() {
    loadToken();
    const hash = location.hash.slice(1);
    if (VIEWS[hash]) ui.tab = hash;
    build();
    if (!token) {
      setNote("No token. Open this page from imece (imece app).");
      return;
    }
    try { await loadEvents(); } catch (e) { /* the refresh below reports the problem */ }
    await refresh(true);
    setInterval(tickLeases, 1000);
    setInterval(function () { refresh(false); }, 15000);
    pollAgent();
    setInterval(function () { if (document.visibilityState === "visible") pollAgent(); }, 2000);
    stream();
  }

  start();
})();
