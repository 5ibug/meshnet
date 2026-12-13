// MeshNet 用户面板（原生 JS，无构建步骤）
// 安全约定：所有来自服务器的数据（设备名等）一律通过 textContent 写入页面，不使用 innerHTML。
"use strict";

// ---------- 接口 ----------

class AuthError extends Error {}

async function api(method, path, body) {
  const opts = {
    method,
    credentials: "same-origin",
    headers: { "X-MeshNet-User": "1" },
  };
  if (body !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const res = await fetch("/user/api" + path, opts);
  if (res.status === 401 && path !== "/login" && path !== "/me/password") {
    showLogin(location.hash === "#register");
    throw new AuthError("请先登录");
  }
  if (res.status === 204) return null;
  let data = null;
  try { data = await res.json(); } catch { /* 无内容 */ }
  if (!res.ok) throw new Error((data && data.error) || `请求失败（${res.status}）`);
  return data;
}

async function act(fn, okMsg) {
  try {
    await fn();
    if (okMsg) toast(okMsg);
    await refresh();
  } catch (e) {
    if (!(e instanceof AuthError)) toast(e.message, true);
  }
}

// ---------- 状态 ----------

let me = null;            // { user, admin, created, server }
let config = { allow_signup: false, server: location.origin };
// 正在批准的授权码（地址为 /user/authorize?code=...）
const authCode = location.pathname.replace(/\/+$/, "") === "/user/authorize"
  ? (new URLSearchParams(location.search).get("code") || "").trim()
  : "";

function showOnly(id) {
  for (const v of ["login-view", "authorize-view", "app-view"]) $("#" + v).hidden = v !== id;
}

// ---------- 登录 / 注册 ----------

function showLogin(register) {
  me = null;
  resetDevices();
  setExpanded($("#toggle-add"), false);
  stopPolling();
  showOnly("login-view");
  const canRegister = config.allow_signup;
  register = register && canRegister;
  $("#login-form").hidden = !!register;
  $("#register-form").hidden = !register;
  $("#to-register-line").hidden = !canRegister;
  $("#login-title").textContent = register ? "注册 MeshNet 账号" : "登录 MeshNet";
  const note = $("#login-note");
  note.hidden = !authCode;
  note.textContent = authCode ? `有一台设备正在请求登录（授权码 ${authCode}）。请先登录${canRegister ? "或注册" : ""}你的账号，然后批准它。` : "";
  $("#login-form").password.value = "";
  $("#register-form").password.value = "";
  $("#register-form").password2.value = "";
  const first = (register ? $("#register-form") : $("#login-form")).user;
  first.focus();
}

$("#to-register").addEventListener("click", () => showLogin(true));
$("#to-login").addEventListener("click", () => showLogin(false));

async function submitting(form, errEl, fn) {
  const btn = form.querySelector("button[type=submit]");
  errEl.textContent = "";
  btn.disabled = true;
  try {
    await fn();
  } catch (err) {
    errEl.textContent = err.message;
  } finally {
    btn.disabled = false;
  }
}

$("#login-form").addEventListener("submit", (e) => {
  e.preventDefault();
  const f = e.target;
  submitting(f, $("#login-error"), async () => {
    await api("POST", "/login", { user: f.user.value, password: f.password.value });
    await enter();
  });
});

$("#register-form").addEventListener("submit", (e) => {
  e.preventDefault();
  const f = e.target;
  submitting(f, $("#register-error"), async () => {
    if (f.password.value !== f.password2.value) throw new Error("两次输入的密码不一致");
    await api("POST", "/register", { user: f.user.value, password: f.password.value });
    await enter();
    if (!authCode) toast("注册成功，按下方步骤添加你的第一台设备");
  });
});

$("#logout").addEventListener("click", async () => {
  try { await api("POST", "/logout"); } catch { /* 忽略 */ }
  showLogin(false);
});

// 登录后进入：有授权码时显示批准页，否则显示设备页。
async function enter() {
  me = await api("GET", "/me");
  $("#me").textContent = me.user;
  $("#admin-link").hidden = !me.admin;
  if (authCode) return showAuthorize();
  showOnly("app-view");
  await route();
}

// ---------- 批准设备登录 ----------

async function showAuthorize() {
  showOnly("authorize-view");
  $("#auth-body").hidden = false;
  $("#auth-result").hidden = true;
  $("#auth-user").textContent = me.user;
  let info;
  try {
    info = await api("GET", "/authorize/" + encodeURIComponent(authCode));
  } catch (e) {
    if (e instanceof AuthError) return;
    return authResult(e.message);
  }
  $("#auth-host").textContent = info.hostname || "（未命名）";
  $("#auth-os").textContent = osName(info.os);
  $("#auth-code").textContent = info.code;
  $("#auth-time").textContent = fmtAgo(info.created) + (info.existing ? "（该设备之前登录过，将沿用原虚拟 IP）" : "");
  $("#auth-approve").focus();
}

function authResult(text) {
  $("#auth-body").hidden = true;
  $("#auth-result").hidden = false;
  $("#auth-result-text").textContent = text;
  // 去掉地址中的授权码，避免刷新后重复处理
  history.replaceState(null, "", "/user/authorize");
}

async function decide(approve) {
  for (const b of [$("#auth-approve"), $("#auth-deny")]) b.disabled = true;
  try {
    await api("POST", "/authorize/" + encodeURIComponent(authCode), { approve });
    authResult(approve
      ? `已批准。设备 ${$("#auth-host").textContent} 几秒内会完成登录，现在可以关闭这个页面。`
      : "已拒绝这次登录请求。");
  } catch (e) {
    if (!(e instanceof AuthError)) authResult(e.message);
  } finally {
    for (const b of [$("#auth-approve"), $("#auth-deny")]) b.disabled = false;
  }
}

// 浏览器里登录着别的账号：退出网页登录后用另一个账号登录，授权码保留在地址里，登录后回到批准页。
$("#auth-switch").addEventListener("click", async () => {
  try { await api("POST", "/logout"); } catch { /* 忽略 */ }
  showLogin(false);
});

$("#auth-approve").addEventListener("click", () => decide(true));
$("#auth-deny").addEventListener("click", () => decide(false));

// ---------- 路由与刷新 ----------

const PAGES = ["devices", "account"];
let pollTimer = null;

function currentTab() {
  const t = location.hash.slice(1);
  return PAGES.includes(t) ? t : "devices";
}

async function route() {
  if (!me || authCode) return;
  const tab = currentTab();
  for (const p of PAGES) $("#page-" + p).hidden = p !== tab;
  for (const a of document.querySelectorAll(".tabs a")) {
    if (a.dataset.tab === tab) a.setAttribute("aria-current", "page");
    else a.removeAttribute("aria-current");
  }
  stopPolling();
  if (tab === "devices") pollTimer = setInterval(() => { if (!document.hidden) refresh(); }, 5000);
  await refresh();
}

function stopPolling() {
  clearInterval(pollTimer);
  pollTimer = null;
}

window.addEventListener("hashchange", route);

async function refresh() {
  if (!me) return;
  try {
    if (currentTab() === "devices") {
      await loadLatest();
      renderDevices(await api("GET", "/devices"));
    }
    else renderAccount();
  } catch (e) {
    if (!(e instanceof AuthError)) toast(e.message, true);
  }
}

// ---------- 设备 ----------

// releases 是官网已发布的版本（新的在前），用来提示哪些设备的客户端可以更新。
// 只和带有该设备系统安装包的版本比较：iOS 等走应用商店的客户端版本号自成一套，不能和桌面版比。
let releases = null;

async function loadLatest() {
  if (releases !== null) return;
  releases = [];
  try {
    const r = await fetch("/api/releases").then((res) => res.json());
    releases = r.releases || [];
  } catch { /* 不提示更新 */ }
}

// latestFor 返回带有 os 系统安装包（平台为 os 或 os-架构）的最新版本，没有时返回空。
function latestFor(os) {
  const rel = releases.find((r) => (r.files || []).some((f) => f.platform === os || f.platform.startsWith(os + "-")));
  return rel ? rel.version : "";
}

function versionCell(d) {
  if (!d.version) return h("td", null, h("span", { class: "cell-sub" }, "未知"));
  const latest = latestFor(d.os);
  const old = latest && cmpVer(d.version, latest) < 0;
  return h("td", { class: "ver" }, d.version,
    old ? h("span", { class: "cell-sub" }, `可更新到 ${latest}`) : null);
}

$("#copy-command").addEventListener("click", () => copyValue($("#up-cmd").textContent, "命令"));

function renderDevices(devs) {
  const first = devs.length === 0;
  const toggle = $("#toggle-add");
  if (first || toggle.hidden) setExpanded(toggle, first);
  toggle.hidden = first;
  $("#add-title").textContent = first ? "添加你的第一台设备" : "添加设备";
  $("#up-cmd").textContent = `meshnet up --server ${me.server}`;
  renderDeviceList(devs);
  $("#devices-table").hidden = first;
  renderTopology(devs);
}

// 至少两台设备时显示拓扑图：一眼看出哪些设备之间是直连、哪些在绕中继。
function renderTopology(devs) {
  const panel = $("#my-topo");
  panel.hidden = devs.length < 2;
  if (panel.hidden) return;
  const links = linkPairs(devs);
  drawTopology($("#topo"), devs, links);
  renderLinkList($("#link-list"), devs, links);
}

function deviceRow(d) {
  return h("tr", null,
    deviceIdentity(d),
    h("td", { class: "ip" }, address(d.ip, "虚拟 IP")),
    h("td", null, h("span", { class: "state" + (d.online ? "" : " off") }, d.online ? "在线" : "离线")),
    versionCell(d),
    h("td", null, connectionInfo(d)),
    h("td", null, d.online ? "现在" : fmtAgo(d.last_seen)),
    h("td", { class: "actions" },
      routesAction(d),
      h("button", { class: "btn-text", onclick: () => renameDevice(d) }, "重命名"),
      h("button", { class: "btn-text danger", onclick: () => removeDevice(d) }, "移除")));
}

async function renameDevice(d) {
  const name = await ask({ title: "重命名设备", ok: "保存", input: { label: "新设备名", value: d.name } });
  if (name == null) return;
  act(async () => {
    const r = await api("PATCH", "/devices/" + encodeURIComponent(d.id), { name });
    toast(`已重命名为 ${r.name}`);
  });
}

async function removeDevice(d) {
  const ok = await ask({
    title: `移除设备 ${d.name}？`,
    text: "设备会立即断开并从你的网络中移除。之后要重新加入，需要在该设备上重新登录。",
    ok: "移除设备", danger: true,
  });
  if (ok) act(() => api("DELETE", "/devices/" + encodeURIComponent(d.id)), `已移除设备 ${d.name}`);
}

// ---------- 账号 ----------

function renderAccount() {
  $("#acct-name").textContent = me.user;
  $("#acct-created").textContent = fmtDate(me.created);
  $("#acct-server").textContent = me.server;
}

$("#my-password").addEventListener("submit", (e) => {
  e.preventDefault();
  const f = e.target;
  act(async () => {
    await api("POST", "/me/password", { old: f.old.value, new: f.new.value });
    f.reset();
  }, "密码已修改");
});

// ---------- 启动 ----------

(async () => {
  try {
    config = await api("GET", "/config");
  } catch { /* 用默认值 */ }
  try {
    await enter();
  } catch (e) {
    if (!(e instanceof AuthError)) {
      showLogin(false);
      $("#login-error").textContent = e.message;
    }
  }
})();
