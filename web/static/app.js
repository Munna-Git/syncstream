// SyncStream browser client. No framework and no build step: plain JavaScript
// that the Go server serves as a static file.
//
// The sync model (see docs/protocol.md):
//   confirmed  = the board exactly as the server ordered it (applied by seq)
//   pending    = my ops the server has not echoed back yet
//   what I see = confirmed + pending replayed on top ("optimistic update")
// When the server echoes one of my ops (same session + client_seq), it moves
// from pending into confirmed. If the server rejects it, it just disappears.

const COLORS = ["yellow", "pink", "blue", "green", "purple", "orange"];
const CURSOR_EVERY_MS = 50;  // at most 20 cursor messages per second
const MOVE_EVERY_MS = 66;    // at most ~15 move ops per second while dragging
const EDIT_DEBOUNCE_MS = 300;

const $ = (id) => document.getElementById(id);

const state = {
  me: null,             // signed-in user {id, username}, or null for a guest
  guestName: "",        // a guest's chosen name (the server makes it guest-<name>)
  role: "",             // owner, editor or viewer in the current room
  room: "",
  session: randomId(),  // one per page load; survives reconnects
  ws: null,
  live: false,
  stopped: false,
  lastSeq: 0,
  clientSeq: 0,
  confirmed: new Map(), // note id -> note
  pending: [],          // [{clientSeq, op}]
  members: new Map(),   // session -> {user, cursor}
  retries: 0,
  reconnectAfterMs: null,
};

// --------------------------------------------------------------- lobby -----
// Before joining a room: sign in, sign up, or continue as a guest.

const params = new URLSearchParams(location.search);
$("room").value = params.get("room") || "demo";
$("guest-room").value = params.get("room") || "demo";
$("guest-name").value = sessionStorage.getItem("syncstream-name") || "";

async function api(method, path, body) {
  const res = await fetch(path, {
    method,
    headers: { "Content-Type": "application/json" }, // the server requires it on changes (CSRF defence)
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const data = res.status === 204 ? {} : await res.json().catch(() => ({}));
  return { ok: res.ok, status: res.status, data };
}

function lobbyError(text) { $("join-error").textContent = text || ""; }

async function refreshLobby() {
  const { ok, data } = await api("GET", "/api/me");
  state.me = ok ? data.user : null; // null: not signed in
  $("signed-out").hidden = !!state.me;
  $("signed-in").hidden = !state.me;
  if (!state.me) return;
  $("me").textContent = state.me.username;
  const rooms = await api("GET", "/api/rooms");
  const list = $("my-rooms");
  list.innerHTML = "";
  for (const r of rooms.data.rooms || []) {
    const li = document.createElement("li");
    const b = document.createElement("button");
    b.type = "button";
    b.className = "link";
    b.textContent = r.id;
    b.addEventListener("click", () => enterRoom(r.id));
    li.append(b, ` ${r.private ? "private" : "public"} · ${r.role}`);
    list.appendChild(li);
  }
  $("my-rooms-empty").hidden = list.children.length > 0;
}

document.querySelectorAll(".tabs button").forEach((tab) => tab.addEventListener("click", () => {
  document.querySelectorAll(".tabs button").forEach((t) => t.classList.toggle("active", t === tab));
  const mode = tab.dataset.tab;
  $("guest-form").hidden = mode !== "guest";
  $("auth-form").hidden = mode === "guest";
  $("auth-submit").textContent = mode === "signup" ? "Create account" : "Sign in";
  $("auth-form").dataset.mode = mode;
  lobbyError("");
}));

$("guest-form").addEventListener("submit", (e) => {
  e.preventDefault();
  state.guestName = $("guest-name").value.trim();
  sessionStorage.setItem("syncstream-name", state.guestName);
  enterRoom($("guest-room").value.trim());
});

$("auth-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const path = $("auth-form").dataset.mode === "signup" ? "/api/signup" : "/api/login";
  const { ok, data } = await api("POST", path, { username: $("username").value.trim(), password: $("password").value });
  if (!ok) return lobbyError(data.error);
  $("password").value = "";
  lobbyError("");
  refreshLobby();
});

$("logout").addEventListener("click", async () => {
  await api("POST", "/api/logout", {});
  refreshLobby();
});

$("room-form").addEventListener("submit", (e) => {
  e.preventDefault();
  enterRoom($("room").value.trim());
});

$("create-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const id = $("new-room").value.trim();
  const { ok, data } = await api("POST", "/api/rooms", { id, private: $("new-private").checked });
  if (!ok) return lobbyError(data.error);
  enterRoom(id);
});

function enterRoom(room) {
  state.room = room;
  history.replaceState(null, "", `?room=${encodeURIComponent(room)}`);
  $("join").hidden = true;
  $("app").hidden = false;
  $("room-name").textContent = room;
  connect();
}

$("copy-link").addEventListener("click", async () => {
  await navigator.clipboard.writeText(location.href);
  toast("Link copied");
});

refreshLobby();

// --------------------------------------------------------- share panel -----
// Owners invite people by username and choose editor or viewer.

$("share").addEventListener("click", () => {
  $("share-panel").hidden = !$("share-panel").hidden;
  if (!$("share-panel").hidden) loadMembers();
});

async function loadMembers() {
  const { ok, data } = await api("GET", `/api/rooms/${state.room}/members`);
  const list = $("member-list");
  list.innerHTML = "";
  if (!ok) return;
  for (const m of data.members) {
    const li = document.createElement("li");
    const remove = document.createElement("button");
    remove.type = "button";
    remove.className = "link";
    remove.textContent = "remove";
    remove.addEventListener("click", async () => {
      await api("DELETE", `/api/rooms/${state.room}/members/${encodeURIComponent(m.username)}`);
      loadMembers();
    });
    li.append(`${m.username} · ${m.role} `, remove);
    list.appendChild(li);
  }
}

$("invite-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const user = $("invite-user").value.trim();
  const { ok, data } = await api("PUT", `/api/rooms/${state.room}/members/${encodeURIComponent(user)}`,
    { role: $("invite-role").value });
  if (!ok) return toast(data.error || "Could not invite");
  $("invite-user").value = "";
  toast(`${user} can now join as ${$("invite-role").value}`);
  loadMembers();
});

// ---------------------------------------------------------- connection -----

async function connect() {
  setStatus(state.retries ? "reconnecting" : "connecting");
  let token;
  try {
    const res = await fetch("/api/token", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ room: state.room, name: state.guestName }),
    });
    const body = await res.json();
    if (!res.ok) {
      // Bad name, no access or not signed in: retrying will not help.
      if (res.status === 400 || res.status === 401 || res.status === 403) return stop(body.error);
      throw new Error(body.error);
    }
    token = body.token;
  } catch (err) {
    return scheduleReconnect();
  }

  const proto = location.protocol === "https:" ? "wss" : "ws";
  // room is only a routing hint for the proxy (every connection to one room
  // goes to the same server); the server trusts the room inside the token.
  const ws = new WebSocket(
    `${proto}://${location.host}/ws?room=${encodeURIComponent(state.room)}&token=${encodeURIComponent(token)}`);
  state.ws = ws;

  ws.onopen = () => send({ type: "hello", session: state.session, last_seq: state.lastSeq });
  ws.onmessage = (e) => handle(JSON.parse(e.data));
  ws.onclose = (e) => {
    if (ws !== state.ws) return; // an old socket we already replaced
    state.live = false;
    switch (e.code) {
      case 4002: return stop("The server rejected a message from this page. Reload to start fresh.");
      case 4003: return; // a newer connection from this same page took over
      case 4013: return stop("This room is full.");
      case 1013: return scheduleReconnect(); // room moving between servers: retry shortly
      case 1012: { // server restarting: wait the delay it gave us
        const delay = state.reconnectAfterMs ?? 1000;
        state.reconnectAfterMs = null;
        setStatus("reconnecting");
        return setTimeout(connect, delay);
      }
      default: return scheduleReconnect(); // 4001 bad token, 4008 too slow, 4029, network loss...
    }
  };
}

// Exponential backoff with jitter: 0.5s, 1s, 2s ... up to 30s, each randomised
// so that many pages that lost the server together do not all return together.
function scheduleReconnect() {
  if (state.stopped) return;
  setStatus("reconnecting");
  const base = Math.min(30000, 500 * 2 ** state.retries);
  state.retries++;
  setTimeout(connect, base * (0.5 + Math.random()));
}

function stop(message) {
  state.stopped = true;
  setStatus("stopped");
  toast(message, 8000);
}

function send(msg) {
  if (state.ws && state.ws.readyState === WebSocket.OPEN) state.ws.send(JSON.stringify(msg));
}

// ------------------------------------------------------------ messages -----

function handle(msg) {
  switch (msg.type) {
    case "welcome": // full board: replace everything we had
      state.confirmed = new Map(Object.entries(msg.board.notes));
      state.lastSeq = msg.seq;
      afterCatchUp(msg);
      break;
    case "replay": // just the ops we missed while disconnected
      for (const so of msg.ops) applyConfirmed(so);
      afterCatchUp(msg);
      break;
    case "op":
      if (msg.seq !== state.lastSeq + 1) {
        // A gap means we missed something. Never guess: reconnect, and the
        // server will send exactly what we are missing.
        state.ws.close();
        return;
      }
      applyConfirmed(msg);
      break;
    case "op_rejected":
      state.pending = state.pending.filter((p) => p.clientSeq !== msg.client_seq);
      if (msg.reason === "forbidden") toast("You can view this room but not edit it");
      else if (msg.reason !== "exists" && msg.reason !== "not_found") toast(`Change not applied: ${msg.reason}`);
      break;
    case "presence":
      for (const m of msg.members) {
        const member = state.members.get(m.session);
        if (member) member.cursor = m.cursor || null;
      }
      renderCursors();
      return;
    case "user_joined":
      state.members.set(msg.member.session, { user: msg.member.user, role: msg.member.role, cursor: null });
      renderMembers();
      return;
    case "user_left":
      state.members.delete(msg.member.session);
      renderMembers();
      renderCursors();
      return;
    case "reconnect":
      state.reconnectAfterMs = msg.after_ms;
      return;
  }
  render();
}

function afterCatchUp(msg) {
  state.lastSeq = msg.seq;
  setRole(msg.you.role);
  state.members = new Map(msg.members.map((m) => [m.session, { user: m.user, role: m.role, cursor: m.cursor || null }]));
  state.live = true;
  state.retries = 0;
  setStatus("live");
  // Anything still pending was never confirmed: send it again. That is safe
  // because ops are idempotent (creating an existing note or deleting a
  // missing one is simply rejected).
  for (const p of state.pending) send({ type: "op", client_seq: p.clientSeq, op: p.op });
  renderMembers();
  renderCursors();
}

function applyConfirmed(so) {
  applyOp(state.confirmed, so.op);
  state.lastSeq = so.seq;
  if (so.from === state.session) {
    state.pending = state.pending.filter((p) => p.clientSeq !== so.client_seq);
  }
}

// Mirrors board.Apply on the server, but lenient: ops that do not apply are skipped.
function applyOp(notes, op) {
  const n = notes.get(op.id);
  switch (op.kind) {
    case "note.create":
      if (!n) notes.set(op.id, { id: op.id, x: op.x, y: op.y, text: op.text, color: op.color });
      break;
    case "note.move":
      if (n) notes.set(op.id, { ...n, x: op.x, y: op.y });
      break;
    case "note.edit":
      if (n) notes.set(op.id, { ...n, text: op.text });
      break;
    case "note.delete":
      notes.delete(op.id);
      break;
  }
}

// Local change: show it immediately, remember it as pending, send it.
function submit(op) {
  const clientSeq = ++state.clientSeq;
  state.pending.push({ clientSeq, op });
  send({ type: "op", client_seq: clientSeq, op });
  render();
}

// ------------------------------------------------------------ rendering ----

const boardEl = $("board");
const noteEls = new Map(); // id -> element
const cursorEls = new Map(); // session -> element

function visibleNotes() {
  const view = new Map(state.confirmed);
  for (const p of state.pending) applyOp(view, p.op);
  return view;
}

function render() {
  const notes = visibleNotes();
  const pendingIds = new Set(state.pending.map((p) => p.op.id));
  for (const [id, note] of notes) {
    let el = noteEls.get(id);
    if (!el) {
      el = makeNoteEl(id);
      noteEls.set(id, el);
      boardEl.appendChild(el);
    }
    if (el !== dragging?.el) {
      el.style.left = `${note.x}px`;
      el.style.top = `${note.y}px`;
    }
    el.style.background = `var(--note-${note.color})`;
    el.classList.toggle("pending", pendingIds.has(id));
    const text = el.querySelector("textarea");
    text.readOnly = !canEdit();
    if (document.activeElement !== text && text.value !== note.text) text.value = note.text;
  }
  for (const [id, el] of noteEls) {
    if (!notes.has(id)) {
      el.remove();
      noteEls.delete(id);
    }
  }
}

function makeNoteEl(id) {
  const el = document.createElement("div");
  el.className = "note";
  el.innerHTML = `<div class="note-head"><button class="note-del" title="Delete note">×</button></div>
                  <textarea class="note-text" maxlength="500" placeholder="Type here"></textarea>`;
  el.querySelector(".note-del").addEventListener("click", () => submit({ kind: "note.delete", id }));

  const text = el.querySelector("textarea");
  let timer;
  text.addEventListener("input", () => {
    clearTimeout(timer);
    timer = setTimeout(() => submit({ kind: "note.edit", id, text: text.value }), EDIT_DEBOUNCE_MS);
  });

  el.querySelector(".note-head").addEventListener("pointerdown", (e) => startDrag(e, id, el));
  return el;
}

function renderMembers() {
  const list = $("members");
  list.innerHTML = "";
  for (const [session, m] of state.members) {
    const li = document.createElement("li");
    const role = m.role && m.role !== "editor" ? ` · ${m.role}` : "";
    li.textContent = (session === state.session ? `${m.user} (you)` : m.user) + role;
    li.style.setProperty("--c", colorFor(m.user));
    list.appendChild(li);
  }
}

function renderCursors() {
  for (const [session, m] of state.members) {
    if (session === state.session || !m.cursor) continue;
    let el = cursorEls.get(session);
    if (!el) {
      el = document.createElement("div");
      el.className = "cursor";
      el.style.setProperty("--c", colorFor(m.user));
      el.innerHTML = `<svg width="16" height="16" viewBox="0 0 16 16"><path d="M1 1l5 14 2-6 6-2z" fill="${colorFor(m.user)}" stroke="white"/></svg><span></span>`;
      el.querySelector("span").textContent = m.user;
      cursorEls.set(session, el);
      boardEl.appendChild(el);
    }
    el.style.left = `${m.cursor.x}px`;
    el.style.top = `${m.cursor.y}px`;
  }
  for (const [session, el] of cursorEls) {
    const m = state.members.get(session);
    if (!m || !m.cursor) {
      el.remove();
      cursorEls.delete(session);
    }
  }
}

// ------------------------------------------------------------- input -------

function boardPoint(e) {
  const r = boardEl.getBoundingClientRect();
  return { x: Math.round(e.clientX - r.left), y: Math.round(e.clientY - r.top) };
}

boardEl.addEventListener("dblclick", (e) => {
  if (e.target !== boardEl || !canEdit()) return;
  const p = boardPoint(e);
  submit({
    kind: "note.create", id: randomId(), x: p.x - 90, y: p.y - 20, text: "",
    color: COLORS[Math.floor(Math.random() * COLORS.length)],
  });
});

let lastCursor = 0;
boardEl.addEventListener("pointermove", (e) => {
  const now = performance.now();
  if (now - lastCursor < CURSOR_EVERY_MS || !state.live) return;
  lastCursor = now;
  send({ type: "cursor", ...boardPoint(e) });
});

let dragging = null;

function startDrag(e, id, el) {
  if (e.target.closest(".note-del") || !canEdit()) return;
  const p = boardPoint(e);
  dragging = { id, el, dx: p.x - el.offsetLeft, dy: p.y - el.offsetTop, lastSent: 0, x: 0, y: 0 };
  el.setPointerCapture(e.pointerId);
  el.addEventListener("pointermove", onDrag);
  el.addEventListener("pointerup", endDrag, { once: true });
}

function onDrag(e) {
  const p = boardPoint(e);
  dragging.x = clamp(p.x - dragging.dx, 0, 2820);
  dragging.y = clamp(p.y - dragging.dy, 0, 1880);
  dragging.el.style.left = `${dragging.x}px`;
  dragging.el.style.top = `${dragging.y}px`;
  const now = performance.now();
  if (now - dragging.lastSent >= MOVE_EVERY_MS) {
    dragging.lastSent = now;
    submit({ kind: "note.move", id: dragging.id, x: dragging.x, y: dragging.y });
  }
}

function endDrag() {
  const d = dragging;
  d.el.removeEventListener("pointermove", onDrag);
  dragging = null;
  if (d.lastSent) submit({ kind: "note.move", id: d.id, x: d.x, y: d.y }); // final position
}

// ------------------------------------------------------------- helpers -----

// The page hides editing for viewers, but that is only for convenience:
// the room on the server rejects their edits anyway.
function canEdit() { return state.role !== "viewer"; }

function setRole(role) {
  state.role = role || "editor";
  document.body.classList.toggle("readonly", !canEdit());
  $("role").textContent = state.role;
  $("role").dataset.role = state.role;
  $("share").hidden = state.role !== "owner";
  $("hint").textContent = canEdit() ? "Double-click to add a note" : "View only";
}

function setStatus(s) {
  const el = $("status");
  el.dataset.state = s;
  el.textContent = s;
}

let toastTimer;
function toast(text, ms = 2500) {
  const el = $("toast");
  el.textContent = text;
  el.classList.add("show");
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => el.classList.remove("show"), ms);
}

function randomId() {
  const bytes = crypto.getRandomValues(new Uint8Array(12));
  return Array.from(bytes, (b) => b.toString(36).padStart(2, "0")).join("").slice(0, 16);
}

function colorFor(name) {
  let h = 0;
  for (const ch of name) h = (h * 31 + ch.charCodeAt(0)) >>> 0;
  return `hsl(${h % 360} 65% 45%)`;
}

function clamp(v, lo, hi) {
  return Math.max(lo, Math.min(hi, v));
}
