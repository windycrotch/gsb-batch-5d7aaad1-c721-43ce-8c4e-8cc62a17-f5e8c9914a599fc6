"use strict";
// The agent's log: what the agent of the imece app does, live. Text from the
// server (task titles, the agent's text, tool output) goes into the page as
// text nodes only.
(function () {
  const API = "/launcher/v1";
  const TOKEN_KEY = "imece-launcher-token"; // the launcher's: one token for its pages
  const MAX = 5000;
  const KINDS = ["agent", "tool", "output", "result", "info", "error"];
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

  async function api(method, path, body) {
    const hasBody = body !== undefined;
    const headers = { Authorization: "Bearer " + token };
    if (hasBody) headers["Content-Type"] = "application/json";
    const resp = await fetch(API + path, { method: method, cache: "no-store", headers: headers, body: hasBody ? JSON.stringify(body) : undefined });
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

  let toastTimer = 0;
  function toast(msg, ok) {
    const t = document.getElementById("toast");
    t.textContent = msg;
    t.className = "show" + (ok ? " ok" : "");
    clearTimeout(toastTimer);
    toastTimer = setTimeout(function () { t.className = ""; }, ok ? 3000 : 8000);
  }

  // ---------- state ----------

  const entries = [];     // every entry the page has, oldest first
  let seq = 0;            // the last sequence number fetched
  let agent = null;       // the agent's state, from the last answer
  let lost = false;       // the launcher does not answer
  const show = { kinds: new Set(KINDS), task: "", text: "", follow: true, from: 0 };
  const tasks = new Map(); // task id -> title, from the "Took task" lines

  function matches(e) {
    if (e.seq <= show.from || !show.kinds.has(e.kind)) return false;
    if (show.task && e.task !== show.task) return false;
    return !show.text || e.text.toLowerCase().indexOf(show.text) >= 0 || (e.task || "").indexOf(show.text) >= 0;
  }

  // ---------- the page ----------

  const el = {};

  function clock(ms) {
    const d = new Date(ms);
    return [d.getHours(), d.getMinutes(), d.getSeconds()].map(function (n) { return String(n).padStart(2, "0"); }).join(":");
  }

  function minutes(ms) {
    const m = Math.floor(ms / 60000);
    return m < 1 ? "less than a minute" : m === 1 ? "1 minute" : m + " minutes";
  }

  const TOOK = /^Took task (\S+), attempt \d+: (.*)$/;

  // A "Took task" line starts a task: it draws a line across the log.
  function row(e) {
    return h("div", { class: "entry k-" + e.kind + (TOOK.test(e.text) ? " start" : "") },
      h("span", { class: "t", title: new Date(e.time).toLocaleString() }, clock(e.time)),
      h("span", { class: "kind" }, e.kind),
      h("span", { class: "task", title: e.task ? (tasks.get(e.task) || e.task) : "" }, e.task || ""),
      h("span", { class: "text" }, e.text));
  }

  function emptyLine() {
    if (!token) return "This page needs its token. Open it from the imece app.";
    if (!entries.length) return "No entries yet. Start the agent; what it does shows here, live.";
    return "No entry matches the filters.";
  }

  function fillLog() {
    const shown = entries.filter(matches);
    if (shown.length) el.log.replaceChildren.apply(el.log, shown.map(row));
    else el.log.replaceChildren(h("div", { class: "empty muted" }, emptyLine()));
    setCount(shown.length);
    if (show.follow) toEnd();
  }

  function setCount(n) {
    el.count.textContent = n === entries.length ? entries.length + " entries" : n + " of " + entries.length + " entries";
  }

  function toEnd() { el.log.scrollTop = el.log.scrollHeight; }

  function setFollow(on) {
    show.follow = on;
    el.follow.checked = on;
    el.jump.hidden = on;
    if (on) toEnd();
  }

  function addEntries(list) {
    let added = 0;
    for (const e of list) {
      if (e.seq <= seq) continue;
      seq = e.seq;
      entries.push(e);
      const m = TOOK.exec(e.text);
      if (m) tasks.set(m[1], m[2]);
      if (matches(e)) {
        if (!el.log.querySelector(".entry")) el.log.replaceChildren();
        el.log.append(row(e));
        added++;
      }
    }
    if (entries.length > MAX) {
      entries.splice(0, entries.length - MAX);
      fillLog();
      return;
    }
    if (added) {
      setCount(el.log.querySelectorAll(".entry").length);
      if (show.follow) toEnd();
    }
  }

  // The state of the agent: a dot, what it does, and a second, quieter line.
  function statusLine() {
    const line = function (dot, one, two) {
      return [h("span", { class: "dot " + dot }), h("div", { class: "what" }, h("div", { class: "line1" }, one), two ? h("div", { class: "line2" }, two) : null)];
    };
    if (lost) return line("bad", "The imece app does not answer.", "The page tries again by itself.");
    if (!agent) return line("", "There is no network yet.", "Make or join one on the Node page.");
    const whose = agent.for === "worker" ? "the worker" : "this node";
    const done = agent.done ? agent.done + " handed back" : "none handed back yet";
    if (agent.phase === "working") {
      return line("ok pulse", "Working on " + agent.title, "Task " + agent.task + " · " + minutes(Date.now() - agent.since) + " · " + agent.tool_calls + " tool calls · " + done);
    }
    if (agent.phase === "waiting") return line("wait", "Waiting for a task", "For " + whose + " · " + done);
    if (agent.last_error) return line("bad", "Stopped", agent.last_error);
    return line("", "The agent is stopped", "It does the tasks of " + whose + " when it runs.");
  }

  let busy = false;
  function renderStatus() {
    el.status.replaceChildren.apply(el.status, statusLine());
    const acts = [];
    if (agent && agent.phase !== "stopped") {
      acts.push(h("button", { type: "button", class: "danger", disabled: busy, onclick: doStop }, "Stop the agent"));
    } else if (agent) {
      acts.push(h("button", { type: "button", class: "primary", disabled: busy || !agent.node_up, title: agent.node_up ? "Start with the settings on the Node page" : "Start the " + agent.for + " first", onclick: doStart }, "Start the agent"));
    }
    el.acts.replaceChildren.apply(el.acts, acts);
    el.foot.replaceChildren();
    if (agent && agent.dir) el.foot.append(h("span", null, "Full output of each run: ", h("code", null, agent.dir + "/agent-logs")));
    if (agent && agent.command) el.foot.append(h("span", null, agent.agent + ": ", h("code", null, agent.command)));
    el.foot.hidden = !el.foot.childNodes.length;
  }

  async function doStart() {
    busy = true; renderStatus();
    try { await api("POST", "/agent/start", { tags: agent.tags_setting || "", agent: agent.agent_setting || "", command: agent.command_setting || "" }); }
    catch (e) { toast(e.message); }
    busy = false;
    await poll();
  }

  async function doStop() {
    busy = true; renderStatus();
    try { await api("POST", "/agent/stop"); } catch (e) { toast(e.message); }
    busy = false;
    await poll();
  }

  function kindButtons() {
    return KINDS.map(function (k) {
      const b = h("button", { type: "button", class: "k-" + k, title: "Show or hide the " + k + " lines", "aria-pressed": String(show.kinds.has(k)), onclick: function () {
        if (show.kinds.has(k)) show.kinds.delete(k); else show.kinds.add(k);
        b.setAttribute("aria-pressed", String(show.kinds.has(k)));
        fillLog();
      } }, k);
      return b;
    });
  }

  function taskSelect() {
    const sel = h("select", { "aria-label": "Task", onchange: function () { show.task = sel.value; fillLog(); } });
    function fill() {
      const cur = show.task;
      const opts = [h("option", { value: "" }, "All tasks")];
      for (const [id, title] of tasks) opts.push(h("option", { value: id }, id + " · " + title));
      sel.replaceChildren.apply(sel, opts);
      sel.value = cur;
    }
    sel.addEventListener("focus", fill);
    fill();
    return sel;
  }

  function build() {
    el.status = h("div", { class: "status" });
    el.acts = h("div", { class: "actions" });
    el.log = h("div", { class: "log mono", role: "log", "aria-live": "off" });
    el.log.addEventListener("scroll", function () {
      const atEnd = el.log.scrollHeight - el.log.scrollTop - el.log.clientHeight < 24;
      if (atEnd !== show.follow) setFollow(atEnd);
    });
    el.count = h("span", { class: "count" });
    el.foot = h("div", { class: "foot", hidden: true });
    el.follow = h("input", { type: "checkbox", checked: true, onchange: function () { setFollow(el.follow.checked); } });
    el.jump = h("button", { type: "button", class: "jump primary", hidden: true, onclick: function () { setFollow(true); } }, "↓ Jump to the newest");
    const search = h("input", { type: "search", placeholder: "Search the log", "aria-label": "Search the log", oninput: function () { show.text = search.value.trim().toLowerCase(); fillLog(); } });
    const menu = h("nav", { class: "nav" },
      h("a", { href: "/", class: "brand" }, h("span", { class: "logo", "aria-hidden": "true" }, "i"), "imece"),
      h("div", { class: "links" }, h("a", { href: "/" }, "Node"), h("a", { href: "/dashboard" }, "Dashboard"),
        h("a", { href: "/agent", class: "current", "aria-current": "page" }, "Agent log")));
    document.getElementById("app").replaceChildren(
      menu,
      h("div", { class: "head" }, el.status, el.acts),
      h("div", { class: "toolbar" },
        h("span", { class: "kinds", role: "group", "aria-label": "Kinds" }, kindButtons()),
        taskSelect(),
        h("label", { class: "search-box", title: "Press / to search" }, svgSearch(), search, h("kbd", null, "/")),
        h("span", { class: "grow" }),
        el.count,
        h("label", { class: "toggle", title: "Keep the newest line in view" }, el.follow, "Follow"),
        h("button", { type: "button", class: "ghost", onclick: function () { show.from = seq; fillLog(); }, title: "Hide the entries shown so far" }, "Clear view")),
      h("div", { class: "logwrap" }, el.log, el.jump),
      el.foot);
    // "/" goes to the search field.
    document.addEventListener("keydown", function (e) {
      const t = e.target;
      if (e.key === "/" && !e.metaKey && !e.ctrlKey && !(t && (t.tagName === "INPUT" || t.tagName === "TEXTAREA" || t.tagName === "SELECT"))) {
        e.preventDefault();
        search.focus();
      }
    });
  }

  function svgSearch() {
    const NS = "http://www.w3.org/2000/svg";
    const svg = document.createElementNS(NS, "svg");
    svg.setAttribute("viewBox", "0 0 24 24");
    svg.setAttribute("class", "ico");
    svg.setAttribute("aria-hidden", "true");
    for (const d of ["M11 3a8 8 0 1 0 0 16 8 8 0 0 0 0-16z", "m21 21-4.3-4.3"]) {
      const p = document.createElementNS(NS, "path");
      p.setAttribute("d", d);
      svg.append(p);
    }
    return svg;
  }

  let polling = false;
  async function poll() {
    if (polling || !token) return;
    polling = true;
    try {
      const r = await api("GET", "/agent/log?after=" + seq + "&limit=" + MAX);
      lost = false;
      agent = r.agent;
      if (r.entries && r.entries.length) addEntries(r.entries);
      else if (!entries.length) fillLog();
    } catch (e) {
      lost = true;
      if (e.status === 401) { token = ""; fillLog(); }
    }
    polling = false;
    renderStatus();
  }

  loadToken();
  build();
  fillLog();
  poll();
  setInterval(function () { if (document.visibilityState === "visible") poll(); }, 1500);
})();
