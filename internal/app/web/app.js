"use strict";

// The token arrives in the URL fragment (never sent to the server in a URL),
// then lives in sessionStorage so reloads keep working.
const token = (() => {
  const m = location.hash.match(/t=([0-9a-f]+)/);
  if (m) {
    try { sessionStorage.setItem("lanlink-token", m[1]); } catch (_) {}
    history.replaceState(null, "", location.pathname);
    return m[1];
  }
  try { return sessionStorage.getItem("lanlink-token") || ""; } catch (_) { return ""; }
})();

const $ = (id) => document.getElementById(id);
let status = null;

async function api(method, path, body) {
  const res = await fetch(path, {
    method,
    headers: { "X-LanLink-Token": token, "Content-Type": "application/json" },
    body: body ? JSON.stringify(body) : undefined,
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || res.statusText);
  return data;
}

function toast(msg) {
  const t = $("toast");
  t.textContent = msg;
  t.classList.remove("hidden");
  clearTimeout(toast.timer);
  toast.timer = setTimeout(() => t.classList.add("hidden"), 1600);
}

async function copy(text, what) {
  if (!text) return;
  try {
    await navigator.clipboard.writeText(text);
  } catch (_) {
    const ta = document.createElement("textarea");
    ta.value = text;
    document.body.appendChild(ta);
    ta.select();
    document.execCommand("copy");
    ta.remove();
  }
  toast(`${what} copied`);
}

function pingClass(ms) {
  if (ms <= 0) return "";
  if (ms < 80) return "good";
  if (ms < 160) return "mid";
  return "bad";
}

function el(tag, cls, text) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text !== undefined) e.textContent = text;
  return e;
}

function memberRow(p, self) {
  const li = el("li", "member" + (self ? " self" : ""));
  const path = self ? "direct" : p.path;
  li.appendChild(el("span", "dot " + (p.online || self ? path : "")));
  const name = el("span", "m-name", p.name || "unnamed");
  const labels = { direct: "direct", relay: "via relay", connecting: "connecting…", offline: "offline" };
  name.appendChild(el("small", "", self ? "you" : labels[path] || ""));
  li.appendChild(name);
  const ip = el("button", "m-ip", p.vip || "—");
  ip.title = "Copy IP";
  ip.addEventListener("click", () => copy(p.vip, "IP"));
  li.appendChild(ip);
  const ping = el("span", "m-ping " + (self ? "" : pingClass(p.rtt_ms)));
  ping.textContent = self ? "" : p.online && p.rtt_ms > 0 ? `${Math.round(p.rtt_ms)} ms` : p.online ? "…" : "";
  li.appendChild(ping);
  return li;
}

function render(s) {
  status = s;
  const c = s.client;
  const st = c ? c.state : "off";
  const power = $("power");
  power.classList.toggle("on", st === "connected");
  power.classList.toggle("busy", st === "connecting" || st === "reconnecting");

  $("me-name").textContent = s.settings.name || "Set your name";
  $("me-ip").textContent = c && c.vip ? c.vip : "Off";
  const stateText = {
    off: "Not connected",
    connecting: "Connecting…",
    connected: "Connected",
    reconnecting: "Reconnecting…",
    stopped: "Stopped",
  };
  $("me-state").textContent = stateText[st] || st;

  const err = s.error || (c && c.error) || "";
  $("banner").textContent = err;
  $("banner").classList.toggle("hidden", !err);

  $("net-name").textContent = s.settings.network || "No network";
  const list = $("members");
  list.replaceChildren();
  if (c && c.vip) {
    list.appendChild(memberRow({ name: s.settings.name, vip: c.vip, online: true }, true));
    for (const p of c.peers) list.appendChild(memberRow(p, false));
    const online = 1 + c.peers.filter((p) => p.online).length;
    $("net-count").textContent = `${online}/${c.peers.length + 1} online`;
  } else {
    $("net-count").textContent = "";
  }
  $("empty").classList.toggle("hidden", !!(c && c.vip));
  $("empty").innerHTML = s.settings.network
    ? "Press the <b>power button</b> to connect."
    : "Press <b>Join or create network</b> to get started.";

  $("host-badge").classList.toggle("hidden", !s.host.running);
  renderHost(s.host);
}

function renderHost(h) {
  $("host-running").classList.toggle("hidden", !h.running);
  $("host-start").classList.toggle("hidden", h.running);
  $("host-stop").classList.toggle("hidden", !h.running);
  if (h.running) {
    if (document.activeElement !== $("host-invite")) $("host-invite").value = h.invite;
    $("host-public").textContent = h.public
      ? `Your public IP: ${h.public}${h.auto_public ? " (from your router)" : ""}`
      : "";
    $("host-note").textContent = h.note || "";
    $("host-note").classList.toggle("hidden", !h.note);
    const label = { opening: "opening…", open: "open", failed: "not opened", manual: "forward manually" };
    const ports = $("host-ports");
    ports.replaceChildren(...(h.ports || []).map((p) => {
      const li = el("li", "port");
      const head = el("div", "port-head");
      head.append(
        el("span", "port-name", `${p.proto} ${p.port}`),
        el("span", "port-purpose", `${p.purpose}${p.required ? " (required)" : " (recommended)"}`),
        el("span", `pill ${p.state}`, label[p.state] || p.state),
      );
      li.append(head);
      if (p.detail && p.state !== "open") li.append(el("div", "port-detail", p.detail));
      return li;
    }));
    const stats = h.stats || {};
    $("host-stats").textContent = `${stats.online || 0} online · ${stats.relayed_packets || 0} packets relayed`;
  }
  if (h.error && !$("host-err").textContent) $("host-err").textContent = h.error;
}

async function refresh() {
  try {
    render(await api("GET", "/api/status"));
  } catch (e) {
    $("banner").textContent = token ? `LanLink is not responding (${e.message})` : "Open LanLink from its shortcut to use this window.";
    $("banner").classList.remove("hidden");
  }
}

// Power button: connect / disconnect.
$("power").addEventListener("click", async () => {
  try {
    if (status && status.connected) {
      await api("POST", "/api/disconnect");
    } else if (!status || !status.settings.network) {
      openJoin();
      return;
    } else {
      await api("POST", "/api/connect");
    }
  } catch (e) {
    $("banner").textContent = e.message;
    $("banner").classList.remove("hidden");
  }
  refresh();
});

$("me-ip").addEventListener("click", () => {
  if (status && status.client && status.client.vip) copy(status.client.vip, "Your IP");
});

// Join dialog.
function openJoin() {
  const f = $("form-join");
  const s = status ? status.settings : {};
  f.name.value = s.name || "";
  f.network.value = s.network || "";
  f.password.value = s.password || "";
  f.invite.value = s.invite || "";
  $("join-err").textContent = "";
  $("dlg-join").showModal();
}
$("btn-join").addEventListener("click", openJoin);
$("form-join").addEventListener("submit", async (ev) => {
  if (ev.submitter && ev.submitter.value !== "ok") return;
  ev.preventDefault();
  const f = ev.target;
  try {
    await api("POST", "/api/settings", {
      ...status.settings,
      name: f.name.value,
      network: f.network.value,
      password: f.password.value,
      invite: f.invite.value,
    });
    if (status.connected) await api("POST", "/api/disconnect");
    await api("POST", "/api/connect");
    $("dlg-join").close();
    refresh();
  } catch (e) {
    $("join-err").textContent = e.message;
  }
});

// Host dialog.
$("btn-host").addEventListener("click", () => {
  const f = $("form-host");
  const h = status ? status.settings.host : {};
  f.public_host.value = h.public_host || "";
  f.port.value = h.port || 51900;
  $("host-err").textContent = "";
  if (status) renderHost(status.host);
  $("dlg-host").showModal();
});
$("host-start").addEventListener("click", async () => {
  const f = $("form-host");
  $("host-err").textContent = "";
  const btn = $("host-start");
  btn.disabled = true;
  btn.textContent = "Starting…";
  try {
    await api("POST", "/api/settings", {
      ...status.settings,
      host: { ...status.settings.host, public_host: f.public_host.value, port: Number(f.port.value) || 51900 },
    });
    await api("POST", "/api/host/start");
    // Reconnect so this PC's own client goes through the built-in server.
    if (status.connected) {
      await api("POST", "/api/disconnect");
      await api("POST", "/api/connect");
    }
    refresh();
  } catch (e) {
    $("host-err").textContent = e.message;
  } finally {
    btn.disabled = false;
    btn.textContent = "Start hosting";
  }
});
$("host-stop").addEventListener("click", async () => {
  try {
    await api("POST", "/api/host/stop");
    if (status.connected) await api("POST", "/api/disconnect");
    refresh();
  } catch (e) {
    $("host-err").textContent = e.message;
  }
});
$("copy-invite").addEventListener("click", () => copy($("host-invite").value, "Invite"));

$("btn-quit").addEventListener("click", async () => {
  if (!confirm("Stop LanLink? Friends will lose their connection to you.")) return;
  try { await api("POST", "/api/quit"); } catch (_) {}
  document.body.replaceChildren(el("p", "empty", "LanLink has stopped. You can close this window."));
});

refresh();
setInterval(refresh, 1000);
