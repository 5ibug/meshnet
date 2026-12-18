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

const PAGES = ["devices", "network", "account"];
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
  if (tab === "devices" || tab === "network") pollTimer = setInterval(() => { if (!document.hidden) refresh(); }, tab === "devices" ? 5000 : 10000);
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
    } else if (currentTab() === "network") {
      const [net, relays] = await Promise.all([api("GET", "/network"), api("GET", "/relays")]);
      renderNetwork(net);
      renderMyRelays(relays);
    } else renderAccount();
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

// ---------- 网络设置：虚拟网段 ----------

let network = null;

function renderNetwork(net) {
  network = net;
  $("#net-prefix").textContent = net.prefix;
  $("#net-default-tag").textContent = net.custom ? `（自定义；默认 ${net.default}）` : "（默认）";
  $("#net-reset").hidden = !net.custom;
  $("#net-rules").textContent = `只能使用私网地址（10.x、172.16–31.x、192.168.x、100.64–127.x），掩码 /${net.min_bits} 到 /${net.max_bits}。` +
    `避开常见的家用网段 192.168.0.x、192.168.1.x。账号下现有 ${net.devices} 台设备。`;
}

async function changePrefix(prefix) {
  const target = prefix || network.default;
  const ok = await ask({
    title: prefix ? `把虚拟网段换成 ${prefix}？` : `恢复默认网段 ${network.default}？`,
    text: `账号下的 ${network.devices} 台设备都会换用 ${target} 中的地址。` +
      "已连接的 0.7.0 及以上版本客户端几秒内自动换用新地址；旧版客户端需要断开后重新连接。" +
      "其他程序里写死的旧虚拟 IP 需要手动改，用 MagicDNS 域名访问的不受影响。",
    ok: "更换网段",
  });
  if (!ok) return;
  act(async () => {
    const net = await api("PUT", "/network", { prefix });
    renderNetwork(net);
    $("#net-form").reset();
    toast(`虚拟网段已换成 ${net.prefix}`);
  });
}

$("#net-form").addEventListener("submit", (e) => {
  e.preventDefault();
  changePrefix(e.target.prefix.value.trim());
});
$("#net-reset").addEventListener("click", () => changePrefix(""));

// ---------- 网络设置：自建中继节点 ----------

function myRelayState(r) {
  if (!r.joined) return h("span", { class: "state off" }, "等待安装");
  if (!r.online) return h("span", { class: "state off" }, r.last_seen ? "失去联系" : "离线");
  if (!r.enabled) return h("span", { class: "state off" }, "已停用");
  return h("span", { class: "state" }, "在线");
}

function myRelayPorts(r) {
  const stun = !r.stun_port ? "无 STUN"
    : r.stun_error ? h("span", { class: "cell-warn", title: r.stun_error }, `UDP ${r.stun_port} 监听失败`)
    : r.online && !r.stun_ok ? `UDP ${r.stun_port}（等待生效）`
    : `UDP ${r.stun_port}`;
  return h("div", null, r.port ? `TCP ${r.port}` : "—", typeof stun === "string" ? h("span", { class: "cell-sub" }, stun) : stun);
}

function renderMyRelays(d) {
  const relays = d.relays || [];
  const online = relays.filter((r) => r.online && r.enabled).length;
  $("#my-relay-sub").textContent = relays.length
    ? (online ? `${online} 个节点在线，本账号设备只使用自己的节点` : "没有在线的节点，本账号设备暂时使用公共节点")
    : `最多 ${d.max} 个`;
  $("#toggle-relay").hidden = relays.length >= d.max;
  $("#relay-intro").hidden = relays.length > 0;
  $("#my-relays-table").hidden = relays.length === 0;
  replaceRows($("#my-relay-rows"), relays.map((r) => {
    const sub = [r.url, [r.version && "v" + r.version, r.addr, r.hostname].filter(Boolean).join("  ·  ")].filter(Boolean);
    const notes = [];
    if (r.join_expires) notes.push(h("span", { class: "cell-sub" }, "安装命令 " + fmtTime(r.join_expires) + " 前有效"));
    if (r.last_seen && !r.online) notes.push(h("span", { class: "cell-sub" }, "最后心跳 " + fmtAgo(r.last_seen)));
    return h("tr", null,
      h("td", null, r.name, sub.map((line) => h("span", { class: "cell-sub" }, line))),
      h("td", null, myRelayState(r), notes),
      h("td", null, myRelayPorts(r)),
      h("td", null, r.online ? `${r.clients} 个连接` : "—", h("span", { class: "cell-sub" }, `${r.in_use} 台设备常驻`)),
      h("td", { class: "actions" },
        h("button", { class: "btn-text", onclick: () => editMyRelay(r) }, "编辑"),
        h("button", { class: "btn-text", onclick: () => myRelayJoin(r) }, r.joined ? "重新安装" : "复制安装命令"),
        h("button", { class: "btn-text", onclick: () => setMyRelayEnabled(r, !r.enabled) }, r.enabled ? "停用" : "启用"),
        h("button", { class: "btn-text danger", onclick: () => deleteMyRelay(r) }, "删除")));
  }));
}

function showJoin(info, title) {
  $("#join-title").textContent = title;
  $("#join-cmd").textContent = info.command;
  const r = info.relay;
  $("#join-ports").textContent = (r.port ? `TCP ${r.port}` : "节点地址的 TCP 端口") + (r.stun_port ? ` 和 UDP ${r.stun_port}` : "");
  $("#join-expires").textContent = `命令只能使用一次，${fmtTime(info.expires)} 前有效。重装节点或换服务器时点“重新安装”生成新命令。`;
  $("#join-box").hidden = false;
  $("#join-box").scrollIntoView({ block: "nearest" });
}

$("#join-copy").addEventListener("click", () => copyValue($("#join-cmd").textContent, "安装命令"));

$("#create-my-relay").addEventListener("submit", (e) => {
  e.preventDefault();
  const f = e.target;
  act(async () => {
    const info = await api("POST", "/relays", { name: f.name.value, url: f.url.value, stun_port: Number(f.stun_port.value) });
    f.reset(); // 同时收起表单
    showJoin(info, `节点 ${info.relay.name} 已添加，在节点服务器上运行安装命令`);
  });
});

async function myRelayJoin(r) {
  if (r.joined) {
    const ok = await ask({
      title: `为 ${r.name} 生成新的安装命令？`,
      text: "用于重装节点或换到另一台服务器。新命令使用后，原来的凭据作废。",
      ok: "生成命令",
    });
    if (!ok) return;
  }
  act(async () => {
    const info = await api("POST", `/relays/${r.id}/join`);
    showJoin(info, `${r.name} 的安装命令`);
    copyValue(info.command, "安装命令");
  });
}

let editingRelay = null;

function editMyRelay(r) {
  editingRelay = r;
  const f = $("#relay-form");
  $("#relay-dialog-title").textContent = `编辑 ${r.name}`;
  $("#relay-dialog-error").textContent = "";
  f.name.value = r.name;
  f.url.value = r.url;
  f.stun_port.value = r.stun_port;
  $("#relay-dialog").showModal();
  f.name.focus();
}

$("#relay-cancel").addEventListener("click", () => $("#relay-dialog").close());

$("#relay-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const f = e.target;
  try {
    await api("PATCH", `/relays/${editingRelay.id}`, { name: f.name.value, url: f.url.value, stun_port: Number(f.stun_port.value) });
    $("#relay-dialog").close("ok");
    toast("已保存");
    refresh();
  } catch (err) {
    if (!(err instanceof AuthError)) $("#relay-dialog-error").textContent = err.message;
  }
});

async function setMyRelayEnabled(r, enabled) {
  if (!enabled) {
    const ok = await ask({
      title: `停用 ${r.name}？`,
      text: "停用后本账号的设备不再使用它；没有其他在线节点时改用公共节点。节点程序继续运行，可以随时重新启用。",
      ok: "停用", danger: true,
    });
    if (!ok) return;
  }
  act(() => api("PATCH", `/relays/${r.id}`, { enabled }), enabled ? `已启用 ${r.name}` : `已停用 ${r.name}`);
}

async function deleteMyRelay(r) {
  const ok = await ask({
    title: `删除节点 ${r.name}？`,
    text: "节点凭据立即作废，设备不再使用它。可以在节点服务器上运行 systemctl disable --now meshrelay 停止程序。",
    ok: "删除节点", danger: true,
  });
  if (ok) act(() => api("DELETE", `/relays/${r.id}`), `已删除 ${r.name}`);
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
