package audible

import (
	"html"
	"net/http"
	"strings"

	"monstrobook/internal/httpx"
)

func (h *Handler) page(w http.ResponseWriter, r *http.Request) error {
	base := html.EscapeString(strings.TrimRight(h.basePath, "/"))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, err := w.Write([]byte(strings.ReplaceAll(settingsPage, "{{BASE}}", base)))
	if err != nil {
		return httpx.Internal("Unable to write Audible settings page", err)
	}
	return nil
}

const settingsPage = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Audible sync · Monstrobook</title>
  <style>
    :root { color-scheme: dark; font-family: ui-sans-serif, system-ui, sans-serif; }
    body { margin: 0; background: #1c1917; color: #f5f5f4; }
    main { max-width: 42rem; margin: 0 auto; padding: 2rem 1.25rem 4rem; }
    h1 { font-size: 1.5rem; margin: 0 0 .5rem; }
    p, li { line-height: 1.5; color: #d6d3d1; }
    a { color: #fdba74; }
    label { display: block; margin: .85rem 0 .35rem; font-weight: 600; }
    input, select, textarea, button { font: inherit; }
    input, select, textarea { width: 100%; box-sizing: border-box; padding: .55rem .7rem; border-radius: .4rem; border: 1px solid #44403c; background: #292524; color: inherit; }
    textarea { min-height: 5.5rem; }
    button { margin-top: 1rem; margin-right: .5rem; padding: .55rem .9rem; border: 0; border-radius: .4rem; background: #ea580c; color: white; cursor: pointer; }
    button.secondary { background: #44403c; }
    button:disabled { opacity: .55; cursor: default; }
    .card { background: #292524; border: 1px solid #44403c; border-radius: .75rem; padding: 1rem 1.1rem; margin-top: 1.25rem; }
    .muted { color: #a8a29e; font-size: .92rem; }
    .error { color: #fca5a5; }
    .ok { color: #86efac; }
    .row { display: flex; gap: .75rem; align-items: center; }
    .row input[type=checkbox] { width: auto; }
  </style>
</head>
<body>
<main>
  <h1>Audible listening progress</h1>
  <p class="muted">Connect your Audible account, then keep Monstrobook and Audible positions in sync. Newest timestamp wins, with a 5 second deadband.</p>
  <p id="auth" class="error" hidden>Sign in to Monstrobook first, then reopen this page. The official web UI stores the session in <code>localStorage.token</code>.</p>
  <div id="app" hidden>
    <div class="card">
      <div id="summary" class="muted">Loading…</div>
    </div>
    <div class="card" id="accountsCard" hidden>
      <div id="accounts"></div>
    </div>
    <div class="card" id="connectCard">
      <label for="marketplace">Marketplace</label>
      <select id="marketplace"></select>
      <label for="label">Label (optional)</label>
      <input id="label" type="text" maxlength="64" placeholder="US Personal">
      <button id="start">Start Audible login</button>
      <p class="muted">Opens Amazon in a new tab. After you sign in, the browser lands on a “page not found” URL. Copy that full URL and paste it below. You can link more than one Audible account.</p>
      <label for="redirect">Redirect URL</label>
      <textarea id="redirect" placeholder="https://www.amazon.com/ap/maplanding?...openid.oa2.authorization_code=..."></textarea>
      <button id="finish">Finish connecting</button>
    </div>
    <div class="card" id="settingsCard" hidden>
      <div class="row">
        <input id="enabled" type="checkbox">
        <label for="enabled" style="margin:0">Audible sync enabled</label>
      </div>
      <p class="muted">When enabled, opening or playing a book pulls that title from Audible, and listening in Monstrobook pushes the same title back. Player ticks are throttled; pause, stop, and close flush promptly.</p>
      <label for="pullTimeout">Open/play pull timeout (seconds)</label>
      <input id="pullTimeout" type="number" min="1" max="30" value="3">
      <p class="muted">How long play start waits for Audible before continuing with the local position. Default 3 seconds.</p>
      <label for="interval">Scheduled full-library sweep</label>
      <select id="interval">
        <option value="0">Off (default)</option>
        <option value="1440">Daily (24 hours)</option>
        <option value="720">Every 12 hours</option>
        <option value="360">Every 6 hours</option>
        <option value="60">Every hour</option>
        <option value="30">Every 30 minutes</option>
        <option value="15">Every 15 minutes</option>
        <option value="custom">Custom interval</option>
      </select>
      <p class="muted">Leave the sweep off unless you start brand-new books in the Audible app and want them to appear in Continue Listening before you open them in Monstrobook. Sync Now still runs a full-library sync on demand.</p>
      <div id="customWrap" hidden>
        <label for="custom">Custom interval (minutes)</label>
        <input id="custom" type="number" min="5" max="10080" value="60">
      </div>
      <button id="save">Save settings</button>
      <button id="sync" class="secondary">Sync now</button>
      <button id="disconnect" class="secondary">Disconnect all Audible accounts</button>
    </div>
    <p id="msg" class="muted"></p>
  </div>
</main>
<script>
const BASE = "{{BASE}}";
const token = () => localStorage.getItem("token");
const $ = (id) => document.getElementById(id);
const msg = (text, cls) => { $("msg").textContent = text || ""; $("msg").className = cls || "muted"; };

async function api(path, opts = {}) {
  const headers = Object.assign({ "Authorization": "Bearer " + token() }, opts.headers || {});
  if (opts.body && !headers["Content-Type"]) headers["Content-Type"] = "application/json";
  let res = await fetch(BASE + path, Object.assign({}, opts, { headers, credentials: "include" }));
  if (res.status === 401) {
    const refreshed = await fetch(BASE + "/auth/refresh", { method: "POST", credentials: "include" });
    if (refreshed.ok) {
      const body = await refreshed.json();
      const next = body.user && body.user.accessToken || body.accessToken;
      if (next) localStorage.setItem("token", next);
      headers.Authorization = "Bearer " + token();
      res = await fetch(BASE + path, Object.assign({}, opts, { headers, credentials: "include" }));
    }
  }
  const text = await res.text();
  let data = null;
  try { data = text ? JSON.parse(text) : null; } catch { data = text; }
  if (!res.ok) throw new Error(typeof data === "string" ? data : (res.status + " " + res.statusText));
  return data;
}

function intervalValue() {
  return $("interval").value === "custom" ? Number($("custom").value) : Number($("interval").value);
}

function fill(status) {
  $("marketplace").innerHTML = (status.marketplaces || []).map(m => '<option value="' + m.code + '">' + m.code.toUpperCase() + " · amazon." + m.domain + "</option>").join("");
  $("connectCard").hidden = false;
  $("accountsCard").hidden = !status.connected;
  $("settingsCard").hidden = !status.connected;
  $("accounts").innerHTML = (status.accounts || []).map(acc => {
    const last = acc.lastSyncAt ? new Date(acc.lastSyncAt).toLocaleString() : "never";
    return '<div class="card"><strong>' + escapeHtml(acc.label) + '</strong> · ' + escapeHtml(acc.marketplace.toUpperCase()) +
      ' · ' + (acc.enabled ? "enabled" : "disabled") + ' · last sync ' + last +
      '<label>Label</label><input data-label="' + acc.id + '" value="' + escapeHtml(acc.label) + '">' +
      '<div class="row"><input data-enabled="' + acc.id + '" type="checkbox"' + (acc.enabled ? " checked" : "") + '><label style="margin:0">Account enabled</label></div>' +
      '<button data-save="' + acc.id + '">Save account</button>' +
      '<button class="secondary" data-sync="' + acc.id + '">Sync this account</button>' +
      '<button class="secondary" data-remove="' + acc.id + '">Disconnect</button></div>';
  }).join("");
  $("accounts").querySelectorAll("[data-save]").forEach(btn => btn.onclick = () => saveAccount(btn.getAttribute("data-save")));
  $("accounts").querySelectorAll("[data-sync]").forEach(btn => btn.onclick = () => syncAccount(btn.getAttribute("data-sync")));
  $("accounts").querySelectorAll("[data-remove]").forEach(btn => btn.onclick = () => removeAccount(btn.getAttribute("data-remove")));
  $("enabled").checked = !!status.enabled;
  $("pullTimeout").value = status.pullTimeoutSeconds || 3;
  const presets = ["0","15","30","60","360","720","1440"];
  if (presets.includes(String(status.intervalMinutes))) {
    $("interval").value = String(status.intervalMinutes);
    $("customWrap").hidden = true;
  } else {
    $("interval").value = "custom";
    $("custom").value = status.intervalMinutes || 60;
    $("customWrap").hidden = false;
  }
  const last = status.lastSyncAt ? new Date(status.lastSyncAt).toLocaleString() : "never";
  const sweep = status.intervalMinutes ? ("every " + status.intervalMinutes + " min") : "off";
  const result = status.lastResult ? ("pulled " + status.lastResult.pulled + ", pushed " + status.lastResult.pushed + ", skipped " + status.lastResult.skipped + ", unmatched " + status.lastResult.unmatched + ", failed " + status.lastResult.failed + (status.lastResult.error ? " · " + status.lastResult.error : "")) : "no sync yet";
  $("summary").textContent = status.connected
    ? ((status.accounts || []).length + " linked account(s) · Audible sync " + (status.enabled ? "on" : "off") + " · library sweep " + sweep + " · last sync " + last + " · " + result)
    : "Not connected.";
}

function escapeHtml(value) {
  return String(value || "").replace(/[&<>"']/g, ch => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[ch]));
}

async function saveAccount(id) {
  try {
    const label = document.querySelector('[data-label="' + id + '"]').value;
    const enabled = document.querySelector('[data-enabled="' + id + '"]').checked;
    fill(await api("/api/me/audible/accounts/" + id, { method: "PATCH", body: JSON.stringify({ label, enabled }) }));
    msg("Account saved.", "ok");
  } catch (err) { msg(err.message, "error"); }
}

async function syncAccount(id) {
  try {
    const result = await api("/api/me/audible/sync", { method: "POST", body: JSON.stringify({ accountId: id }) });
    fill(await api("/api/me/audible"));
    msg("Account sync finished: pulled " + result.pulled + ", pushed " + result.pushed + ".", "ok");
  } catch (err) { msg(err.message, "error"); }
}

async function removeAccount(id) {
  try {
    fill(await api("/api/me/audible/accounts/" + id, { method: "DELETE" }));
    msg("Account disconnected.", "ok");
  } catch (err) { msg(err.message, "error"); }
}

async function load() {
  if (!token()) { $("auth").hidden = false; return; }
  $("app").hidden = false;
  fill(await api("/api/me/audible"));
}

$("interval").onchange = () => { $("customWrap").hidden = $("interval").value !== "custom"; };
$("start").onclick = async () => {
  try {
    const started = await api("/api/me/audible/connect", { method: "POST", body: JSON.stringify({ marketplace: $("marketplace").value, label: $("label").value }) });
    window.open(started.loginUrl, "_blank", "noopener");
    msg("Amazon login opened. Paste the final redirect URL after signing in.", "ok");
  } catch (err) { msg(err.message, "error"); }
};
$("finish").onclick = async () => {
  try {
    fill(await api("/api/me/audible/complete", { method: "POST", body: JSON.stringify({ redirectUrl: $("redirect").value, label: $("label").value }) }));
    msg("Audible connected.", "ok");
  } catch (err) { msg(err.message, "error"); }
};
$("save").onclick = async () => {
  try {
    fill(await api("/api/me/audible", { method: "PATCH", body: JSON.stringify({ enabled: $("enabled").checked, intervalMinutes: intervalValue(), pullTimeoutSeconds: Number($("pullTimeout").value) }) }));
    msg("Settings saved.", "ok");
  } catch (err) { msg(err.message, "error"); }
};
$("sync").onclick = async () => {
  try {
    const result = await api("/api/me/audible/sync", { method: "POST" });
    fill(await api("/api/me/audible"));
    msg("Sync finished: pulled " + result.pulled + ", pushed " + result.pushed + ".", "ok");
  } catch (err) { msg(err.message, "error"); }
};
$("disconnect").onclick = async () => {
  try {
    fill(await api("/api/me/audible", { method: "DELETE" }));
    msg("All Audible accounts disconnected.", "ok");
  } catch (err) { msg(err.message, "error"); }
};
load().catch(err => msg(err.message, "error"));
</script>
</body>
</html>
`
