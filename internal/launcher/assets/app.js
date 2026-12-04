"use strict";
// The imece launcher: make or join a network, start and stop the node, show
// or change the secret. While the node runs, the dashboard (/dashboard) is
// one click away. Text from the server goes into the page as text
// nodes only. The secret is fetched only when the user asks to see it.
(function () {
  const API = "/launcher/v1";
  const TOKEN_KEY = "imece-launcher-token";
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

  // What the page holds between renders: the last state, a secret on show,
  // and what the user has typed.
  let state = null;
  let shownSecret = "";   // not empty while the secret is on screen
  let busy = false;
  const drafts = { name: "", port: "", secret: "", newSecret: "", workerName: "", agentTags: null, agentID: null, agentCommand: null };

  async function act(fn) {
    if (busy) return;
    busy = true;
    render();
    try { await fn(); } catch (e) { toast(e.message); if (e.status === 401) token = ""; }
    busy = false;
    await refresh();
  }

  async function refresh() {
    try {
      state = await api("GET", "/state");
      if (!drafts.name) drafts.name = state.default_name || "";
    } catch (e) {
      state = null;
      toast(e.message);
    }
    render();
  }

  function field(label, key, props) {
    const input = h("input", Object.assign({ type: "text", value: drafts[key], autocomplete: "off", spellcheck: false }, props || {}));
    input.addEventListener("input", function () { drafts[key] = input.value; });
    return h("label", null, h("span", null, label), input);
  }

  function secretArea(key) {
    const ta = h("textarea", { placeholder: "imece-secret-v2:...", spellcheck: false, autocomplete: "off" });
    ta.value = drafts[key];
    ta.addEventListener("input", function () { drafts[key] = ta.value; });
    return h("label", null, h("span", null, "Network secret"), ta);
  }

  function copy(text) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(function () { toast("Copied.", true); }, function () { toast("Could not copy; select the text and copy it yourself."); });
    } else {
      toast("Select the text and copy it yourself.");
    }
  }

  // ---------- screens ----------

  // The screen comes from the address hash: "" (start), "create" or "join".
  function view() {
    const v = location.hash.replace(/^#\/?/, "");
    return v === "create" || v === "join" ? v : "";
  }
  function go(v) {
    if (view() === v) render();
    else location.hash = v;
  }

  // The top menu is the same on every page of the app: Node, Dashboard, Agent log.
  // Create and Join are in it only while this machine has no network.
  function menu() {
    const v = view();
    function item(name, label) {
      return h("a", { href: "#" + name, class: v === name ? "current" : "", "aria-current": v === name ? "page" : null }, label);
    }
    const configured = state && state.configured;
    const dash = state && state.dashboard
      ? h("a", { href: "/dashboard" }, "Dashboard")
      : h("span", { class: "off", title: "Start the node to open the dashboard" }, "Dashboard");
    return h("nav", { class: "nav" },
      h("a", { href: "#", class: "brand" }, h("span", { class: "logo", "aria-hidden": "true" }, "i"), "imece"),
      h("div", { class: "links" }, item("", "Node"),
        configured ? null : item("create", "Create"), configured ? null : item("join", "Join"),
        dash, configured ? h("a", { href: "/agent" }, "Agent log") : null));
  }

  function start() {
    return [
      h("h1", null, "imece"),
      h("p", { class: "muted" }, "Share work with people you trust, directly between your machines. Start a network, or join one a friend has made."),
      h("div", { class: "choices" },
        h("a", { href: "#create", class: "choice" },
          h("strong", null, "Create Network"),
          h("span", null, "Start a new network and get its secret.")),
        h("a", { href: "#join", class: "choice" },
          h("strong", null, "Join Network"),
          h("span", null, "Paste the secret a friend gave you."))),
    ];
  }

  function already() {
    return h("div", { class: "section" },
      h("p", null, "This machine already belongs to network ", h("code", null, state.network), "."),
      h("div", { class: "actions" }, h("a", { href: "#", class: "btn primary" }, "Go to your node")));
  }

  function createForm() {
    return [
      h("h1", null, "Create Network"),
      state.configured ? already() : h("div", { class: "section" },
        h("p", { class: "muted" }, "You get a secret. Whoever you give it to can join."),
        field("This node's name", "name"),
        field("Port (optional)", "port", { inputMode: "numeric", placeholder: "9715" }),
        h("div", { class: "actions" },
          h("button", { class: "primary", disabled: busy, onclick: doInit }, "Make the network"),
          h("a", { href: "#", class: "btn" }, "Back"))),
    ];
  }

  // On a machine that has a node, Join adds a worker to its network instead:
  // a second node here, which takes tasks as any other member does.
  function addWorker() {
    if (state.worker) {
      return h("div", { class: "section" },
        h("p", null, "This machine belongs to network ", h("code", null, state.network), " and has a worker."),
        h("div", { class: "actions" }, h("a", { href: "#", class: "btn primary" }, "Go to your node")));
    }
    return h("div", { class: "section" },
      h("p", null, "This machine already belongs to network ", h("code", null, state.network), "."),
      h("p", { class: "muted" }, "Add a worker: a second node of the same network on this machine. A node never takes the tasks it gives out; the worker takes them, as any other member does, and the agent on the node page does them."),
      field("The worker's name", "workerName", { placeholder: (state.default_name || "") + "-worker" }),
      h("div", { class: "actions" },
        h("button", { class: "primary", disabled: busy, onclick: doAddWorker }, "Add a worker"),
        h("a", { href: "#", class: "btn" }, "Back")));
  }

  function joinForm() {
    return [
      h("h1", null, "Join Network"),
      state.configured ? addWorker() : h("div", { class: "section" },
        h("p", { class: "muted" }, "Paste the secret you were given."),
        field("This node's name", "name"),
        secretArea("secret"),
        h("div", { class: "actions" },
          h("button", { class: "primary", disabled: busy, onclick: doJoin }, "Join"),
          h("a", { href: "#", class: "btn" }, "Back"))),
    ];
  }

  function portValue() {
    const p = parseInt(drafts.port, 10);
    return Number.isFinite(p) ? p : 0;
  }

  function doInit() {
    return act(async function () {
      const r = await api("POST", "/init", { name: drafts.name, port: portValue() });
      shownSecret = r.secret;
      drafts.port = "";
      go("");
    });
  }

  function doAddWorker() {
    return act(async function () {
      await api("POST", "/worker", { name: drafts.workerName });
      drafts.workerName = "";
      toast("The worker is running.", true);
      go("");
    });
  }

  function doJoin() {
    return act(async function () {
      await api("POST", "/join", { name: drafts.name, port: portValue(), secret: drafts.secret });
      drafts.secret = "";
      drafts.port = "";
      toast("Joined the network.", true);
      go("");
    });
  }

  function secretBox(text, lead) {
    return h("div", null,
      lead ? h("p", null, lead) : null,
      h("div", { class: "secret mono" }, text),
      h("div", { class: "actions" },
        h("button", { onclick: function () { copy(text); } }, "Copy"),
        h("button", { onclick: function () { shownSecret = ""; render(); } }, "Hide")));
  }

  function home() {
    const running = state.running;
    const other = state.elsewhere;
    const w = state.worker;
    const workerUp = !!(w && (w.running || w.elsewhere));
    const kids = [
      h("h1", null, "imece"),
      h("div", { class: "status" },
        h("span", { class: "dot " + (running || other ? "ok" : "") }),
        h("span", null, running ? "Your node is running." : other ? "A node is running from another program." : "Your node is stopped."),
        h("span", { class: "muted mono" }, "network " + state.network)),
    ];
    if (other) kids.push(h("p", { class: "note" }, "This node was started with `imece node`, so its dashboard is not on this page. Stop it, then start the node here."));
    if (state.last_error) kids.push(h("p", { class: "note" }, "The node stopped with an error: " + state.last_error));

    const acts = [];
    if (running || other) {
      if (state.dashboard) acts.push(h("a", { class: "btn primary", href: "/dashboard" }, "Open the dashboard"));
      if (running) acts.push(h("button", { class: "danger", disabled: busy, onclick: doStop }, "Stop the node"));
    } else {
      acts.push(h("button", { class: "primary", disabled: busy, onclick: doStart }, busy ? "Starting…" : "Start the node"));
    }
    kids.push(h("div", { class: "actions" }, acts));

    kids.push(workerSection());
    kids.push(agentSection());

    const sec = h("div", { class: "section" }, h("h2", null, "Add a member"),
      h("p", { class: "muted" }, "Whoever holds the network's secret is a member. Give it to a new member over a channel you trust."));
    if (shownSecret) sec.append(secretBox(shownSecret, null));
    else sec.append(h("div", { class: "actions" }, h("button", { disabled: busy, onclick: doShow }, "Show the secret")));
    kids.push(sec);

    const change = h("div", { class: "section" }, h("h2", null, "Change the secret"));
    if (running || other || workerUp) {
      change.append(h("p", { class: "muted" }, workerUp ? "Stop the node and the worker first." : "Stop the node first."));
    } else {
      change.append(
        h("p", { class: "muted" }, "To shut someone out, make a new secret and give it to everyone who stays. Members without it are out from then on, but keep what they already received."),
        h("div", { class: "actions" }, h("button", { disabled: busy, onclick: doNewSecret }, "Make a new secret")),
        h("p", { class: "muted" }, "Or switch to a secret another member made:"),
        secretArea("newSecret"),
        h("div", { class: "actions" }, h("button", { disabled: busy, onclick: doSetSecret }, "Switch to this secret")));
    }
    kids.push(change);

    const del = h("div", { class: "section" }, h("h2", null, "Delete this node"));
    if (running || other || workerUp) {
      del.append(h("p", { class: "muted" }, workerUp ? "Stop the node and the worker first." : "Stop the node first."));
    } else {
      del.append(
        h("p", { class: "muted" }, "Removes this machine's node and its worker: their keys, the network secret, your tasks and every file they hold. The other members keep the network; to come back you need its secret and a new node."),
        h("div", { class: "actions" }, h("button", { class: "danger", disabled: busy, onclick: doDelete }, "Delete the node")));
    }
    kids.push(del);
    kids.push(h("p", { class: "muted" }, "Node folder: ", h("code", null, state.dir)));
    return kids;
  }

  function workerSection() {
    const w = state.worker;
    const box = h("div", { class: "section" }, h("h2", null, "Worker"));
    if (!w) {
      box.append(
        h("p", { class: "muted" }, "A node never takes the tasks it gives out. To let this machine take tasks too, add a worker: a second node of this network here."),
        h("div", { class: "actions" }, h("a", { href: "#join", class: "btn" }, "Add a worker")));
      return box;
    }
    box.append(h("div", { class: "status" },
      h("span", { class: "dot " + (w.running || w.elsewhere ? "ok" : "") }),
      h("span", null, w.running ? "The worker is running." : w.elsewhere ? "The worker runs from another program." : "The worker is stopped."),
      h("span", { class: "muted mono" }, "network " + w.network)));
    if (w.network !== state.network) box.append(h("p", { class: "note" }, "The worker is in another network than the node. Delete it and add it again."));
    if (w.last_error) box.append(h("p", { class: "note" }, "The worker stopped with an error: " + w.last_error));
    const acts = [];
    if (w.running) acts.push(h("button", { disabled: busy, onclick: doWorkerStop }, "Stop the worker"));
    else if (!w.elsewhere) {
      acts.push(h("button", { class: "primary", disabled: busy, onclick: doWorkerStart }, "Start the worker"));
      acts.push(h("button", { class: "danger", disabled: busy, onclick: doWorkerDelete }, "Delete the worker"));
    }
    box.append(h("div", { class: "actions" }, acts));
    box.append(
      h("p", { class: "muted" }, "The agent below does the worker's tasks."),
      h("p", { class: "muted" }, "Worker folder: ", h("code", null, w.dir)));
    return box;
  }

  // ---------- the agent ----------

  function minutes(ms) {
    const m = Math.floor(ms / 60000);
    return m < 1 ? "less than a minute" : m === 1 ? "1 minute" : m + " minutes";
  }

  function agentSection() {
    const a = state.agent;
    const box = h("div", { class: "section" }, h("h2", null, "Agent"));
    if (!a) return box;
    if (drafts.agentTags === null) drafts.agentTags = a.tags_setting || "";
    if (drafts.agentID === null) drafts.agentID = a.agent_setting || "";
    if (drafts.agentCommand === null) drafts.agentCommand = a.command_setting || "";
    const agents = a.agents || [];
    const chosen = agents.find(function (x) { return x.id === drafts.agentID; }) || agents[0] || { id: "", name: "the agent" };
    const whose = a.for === "worker" ? "the worker" : "this node";
    let line;
    if (a.phase === "working") line = "Working on task " + a.task + ": " + a.title + " (" + minutes(Date.now() - a.since) + ", " + a.tool_calls + " tool calls)";
    else if (a.phase === "waiting") line = "Waiting for a task for " + whose + ". No model runs while it waits.";
    else line = "The agent is stopped.";
    box.append(h("div", { class: "status" },
      h("span", { class: "dot " + (a.phase === "working" ? "ok" : a.phase === "waiting" ? "wait" : "") }),
      h("span", null, line)));
    if (a.phase !== "stopped" && a.done) box.append(h("p", { class: "muted" }, "Tasks handed back since the start: " + a.done));
    if (a.last_error && a.phase === "stopped") box.append(h("p", { class: "note" }, a.last_error));
    const acts = [];
    if (a.phase === "stopped") {
      box.append(
        h("p", { class: "muted" }, "The agent does the tasks that " + whose + " takes, one after another. For each task it starts a coding agent in the task's folder, with the task in its prompt and every permission: a member of the network can have it run any command on this machine."),
        agentSelect(agents),
        field("Tags this machine offers (comma-separated, optional)", "agentTags", { placeholder: "go, docs" }),
        field("The command of " + chosen.name + " (optional)", "agentCommand", { placeholder: "found on the PATH" }));
      if (!a.node_up) box.append(h("p", { class: "note" }, "Start " + whose + " first."));
      acts.push(h("button", { class: "primary", disabled: busy || !a.node_up, onclick: doAgentStart }, "Start the agent"));
    } else {
      acts.push(h("button", { class: "danger", disabled: busy, onclick: doAgentStop }, "Stop the agent"));
      if (a.tags && a.tags.length) box.append(h("p", { class: "muted" }, "Tags: " + a.tags.join(", ")));
      box.append(h("p", { class: "muted" }, a.agent + ": ", h("code", null, a.command)));
    }
    // The log has a page of its own (/agent).
    acts.push(h("a", { class: "btn", href: "/agent" }, "Open the log"));
    box.append(h("div", { class: "actions" }, acts));
    return box;
  }

  // agentSelect chooses the coding agent; the command field follows it.
  function agentSelect(agents) {
    const sel = h("select", { onchange: function () { drafts.agentID = sel.value; drafts.agentCommand = ""; render(); } },
      agents.map(function (x) { return h("option", { value: x.id, selected: x.id === drafts.agentID }, x.name); }));
    return h("label", null, h("span", null, "Coding agent"), sel);
  }

  function doAgentStart() {
    return act(async function () {
      await api("POST", "/agent/start", { tags: drafts.agentTags || "", agent: drafts.agentID || "", command: drafts.agentCommand || "" });
    });
  }
  function doAgentStop() { return act(async function () { await api("POST", "/agent/stop"); }); }

  function doWorkerStart() { return act(async function () { await api("POST", "/worker/start"); }); }
  function doWorkerStop() { return act(async function () { await api("POST", "/worker/stop"); }); }
  function doWorkerDelete() {
    if (!confirm("Delete the worker? Its key and the tasks it took are removed from this machine.")) return;
    return act(async function () { await api("POST", "/worker/delete"); });
  }

  function doDelete() {
    if (!confirm("Delete this node? Its key, the network secret, your tasks and files are removed from this machine. This cannot be undone.")) return;
    return act(async function () {
      await api("POST", "/delete", { network: state.network });
      shownSecret = "";
      drafts.name = "";
      drafts.secret = "";
      toast("The node is deleted.", true);
      go("");
    });
  }

  function doStart() { return act(async function () { await api("POST", "/start"); }); }
  // The node runs: the dashboard is the page to look at.
  function doStop() { return act(async function () { await api("POST", "/stop"); }); }
  function doShow() { return act(async function () { shownSecret = (await api("GET", "/secret")).secret; }); }
  function doNewSecret() {
    if (!confirm("Make a new secret? Members who do not get it will be out of the network.")) return;
    return act(async function () { shownSecret = (await api("POST", "/secret/new")).secret; });
  }
  function doSetSecret() {
    return act(async function () {
      await api("POST", "/secret/set", { secret: drafts.newSecret });
      drafts.newSecret = "";
      shownSecret = "";
      toast("Switched to the new secret.", true);
    });
  }

  function render() {
    const app = document.getElementById("app");
    const main = h("main");
    const v = view();
    if (!state) {
      main.append(h("p", { class: "muted" }, token ? "Could not reach the launcher." : "This page needs its token. Open imece with `imece app --attach` in a terminal, or from the imece app; it opens this address with the token."));
    } else if (v === "create") {
      main.append(...createForm());
    } else if (v === "join") {
      main.append(...joinForm());
    } else if (!state.configured) {
      main.append(...start());
    } else {
      main.append(...home());
    }
    app.replaceChildren(menu(), main);
  }

  loadToken();
  window.addEventListener("hashchange", render);
  refresh();
  // Poll for a node that stopped or started elsewhere, but never while the
  // user is typing: a render would take the focus away.
  function typing() {
    const a = document.activeElement;
    return a && (a.tagName === "INPUT" || a.tagName === "TEXTAREA");
  }
  setInterval(function () {
    if (!busy && !typing() && document.visibilityState === "visible") refresh();
  }, 5000);

})();
