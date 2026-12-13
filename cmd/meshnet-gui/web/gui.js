// MeshNet 桌面客户端界面（原生 JS）。数据来自同进程 Go 代码提供的 /api/*，由它转发给后台服务的本地接口。
// 安全约定：服务器数据一律用 textContent 写入页面。
"use strict";

const $ = (s) => document.querySelector(s);

function h(tag, attrs, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v == null || v === false) continue;
    if (k === "class") el.className = v;
    else if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
    else el.setAttribute(k, v);
  }
  for (const c of children.flat()) {
    if (c == null || c === false) continue;
    el.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return el;
}

async function api(method, path, body) {
  const opts = { method, headers: {} };
  if (body !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const res = await fetch("/api" + path, opts);
  let data = null;
  try { data = await res.json(); } catch { /* 无内容 */ }
  if (!res.ok) throw new Error((data && data.error) || `请求失败（${res.status}）`);
  return data;
}

let toastTimer;
function toast(msg, isError) {
  const t = $("#toast");
  t.textContent = msg;
  t.classList.toggle("error", !!isError);
  t.classList.add("show");
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => t.classList.remove("show"), isError ? 5000 : 1800);
}

async function act(fn, okMsg) {
  try {
    await fn();
    if (okMsg) toast(okMsg);
  } catch (e) {
    toast(e.message, true);
  }
  refresh();
}

const copy = (text) => act(() => api("POST", "/copy", { text }), "已复制 " + text);

const OS = { darwin: "macOS", windows: "Windows", linux: "Linux" };
const NAT = { none: "无（公网 IP）", easy: "锥型", hard: "对称型" };

function fmtBytes(n) {
  if (!n) return "0 B";
  const u = ["B", "KB", "MB", "GB", "TB"];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return (i ? n.toFixed(1) : n) + " " + u[i];
}

function fmtAgo(t) {
  const d = new Date(t);
  if (!t || d.getFullYear() < 2000) return "";
  const s = (Date.now() - d) / 1000;
  if (s < 3600) return Math.max(1, Math.floor(s / 60)) + " 分钟前在线";
  if (s < 86400) return Math.floor(s / 3600) + " 小时前在线";
  return Math.floor(s / 86400) + " 天前在线";
}

// ---------- 渲染 ----------

let last = null;

function setPill(text, cls) {
  const p = $("#pill");
  p.textContent = text;
  p.className = "pill " + (cls || "");
}

function button(text, primary, onclick) {
  return h("button", { class: "btn" + (primary ? " primary" : ""), onclick }, text);
}

function showNotice(title, text, actions, code) {
  $("#running").hidden = true;
  $("#notice").hidden = false;
  $("#notice-title").textContent = title;
  $("#notice-text").textContent = text;
  $("#notice-code").hidden = !code;
  $("#notice-code").textContent = code || "";
  $("#notice-actions").replaceChildren(...actions);
}

function render(r) {
  last = r;
  renderApp(r);
  const st = r.status;
  const toggle = $("#toggle");
  toggle.hidden = true;
  $("#logout").hidden = !st || st.state === "needs_login" || st.state === "logging_in";
  $("#account").textContent = st && st.user ? `${st.user} @ ${String(st.server).replace(/^https?:\/\//, "")}` : "";

  if (!r.running) {
    setPill("后台服务未运行", "bad");
    showNotice("后台服务没有运行",
      "MeshNet 需要一个以管理员权限运行的后台服务来创建虚拟网卡。安装后会开机自动启动，之后这个窗口就能直接连接、断开。",
      [button("安装并启动后台服务", true, install)]);
    return;
  }
  switch (st.state) {
    case "needs_login":
      setPill("未登录");
      showNotice("登录 MeshNet",
        "在浏览器中登录账号并批准本设备。还没有账号可以在打开的网页上注册；网页上登录着其他账号时，点“换一个账号登录”。",
        [button("在浏览器中登录", true, login)]);
      return;
    case "logging_in":
      setPill("等待批准", "wait");
      showNotice("在浏览器中批准本设备",
        "请在打开的网页上登录账号，核对授权码与下面一致后点“批准登录”。",
        [button("重新打开浏览器", false, () => act(() => api("POST", "/open", { url: st.auth_url })))],
        st.auth_code);
      return;
    case "stopped":
      setPill("已断开");
      showNotice("已断开", "其他设备暂时访问不到本机。", [button("连接", true, up)]);
      return;
    case "starting":
      setPill(st.error ? "连接失败" : "正在连接", st.error ? "bad" : "wait");
      showNotice(st.error ? "连接失败，稍后自动重试" : "正在连接…", st.error || "", [button("断开", false, down)]);
      return;
  }

  // 已连接
  setPill("已连接", "on");
  toggle.hidden = false;
  toggle.textContent = "断开";
  toggle.onclick = down;
  $("#notice").hidden = true;
  $("#running").hidden = false;

  $("#self-name").textContent = st.self.name + "（本机）";
  $("#self-ip").textContent = st.self.ip;
  $("#self-ip").onclick = () => copy(st.self.ip);
  $("#self-dns").textContent = st.dns_name || "";
  $("#self-dns").onclick = () => copy(st.dns_name);

  const facts = [
    ["中继", relaySummary(st), !st.relay_connected],
    ["NAT", NAT[st.nat] || "探测中"],
    ["IPv6", st.ipv6 ? "可用" : "不可用"],
  ];
  if (st.portmap) facts.push(["端口映射", st.portmap]);
  facts.push(["子网路由", h("span", null, routesSummary(st), " ", h("button", { class: "link", onclick: () => openRoutes(st) }, "设置"))]);
  $("#facts").replaceChildren(...facts.flatMap(([k, v, bad]) => [h("dt", null, k), h("dd", { class: bad ? "bad" : null }, v)]));
  lastStatus = st;

  const peers = st.peers || [];
  const online = peers.filter((p) => p.online).length;
  $("#peer-count").textContent = peers.length ? `${peers.length} 台，${online} 台在线` : "";
  $("#peers-empty").hidden = peers.length > 0;
  $("#peers").replaceChildren(...peers.map(peerRow));
}

function peerRow(p) {
  let via;
  if (p.path === "direct") {
    via = h("span", { class: "via direct", title: p.addr || "" }, `直连 ${p.latency_ms ? p.latency_ms.toFixed(1) + " ms" : ""}`);
  } else if (p.path === "relay") {
    via = h("span", { class: "via relay", title: p.addr ? `直连 ${p.addr} 丢包过多，暂走中继` : "未能打通直连，经服务器中继" }, "中继");
  } else {
    via = h("span", { class: "via off" }, "离线");
  }
  const sub = [OS[p.os] || p.os, p.path !== "offline" && (p.rx_bytes + p.tx_bytes) ? `收 ${fmtBytes(p.rx_bytes)} · 发 ${fmtBytes(p.tx_bytes)}` : "", p.path === "offline" ? fmtAgo(p.last_seen) : ""].filter(Boolean).join("  ");
  const routes = (p.routes || []).map((r) => r.active
    ? h("span", { class: "peer-route" }, `经它访问局域网 ${r.prefix}`)
    : h("span", { class: "peer-route unused", title: r.note || "" }, `转发 ${r.prefix}（未使用：${r.note || "未知原因"}）`));
  return h("li", { class: "peer" + (p.online ? "" : " off") },
    h("div", { class: "peer-name" }, p.name, h("span", { class: "peer-sub" }, sub), ...routes),
    h("span", { class: "ip" }, p.ip),
    h("span", { class: "via-cell" }, via),
    h("span", { class: "peer-actions" },
      h("button", { class: "chip", onclick: () => copy(p.ip), title: "复制 IP" }, "复制 IP"),
      p.dns_name ? h("button", { class: "chip", onclick: () => copy(p.dns_name), title: p.dns_name }, "复制域名") : null));
}

// ---------- 子网路由 ----------

let lastStatus = null;

function routeParts(st) {
  const adv = st.advertise_routes || [];
  const approved = (st.self && st.self.routes) || [];
  return { on: adv.filter((r) => approved.includes(r)), pending: adv.filter((r) => !approved.includes(r)) };
}

// 中继：只有一个中继时显示"已连接"；有多个中继节点时显示常驻节点和延迟
function relaySummary(st) {
  if (!st.relay_connected) return "未连接";
  const rs = st.relays || [];
  if (!rs.length) return "已连接";
  const lat = (r) => (r.latency_ms > 0 ? `${Math.round(r.latency_ms)}ms` : "测速中");
  const home = rs.find((r) => r.home) || rs[0];
  const others = rs.filter((r) => r !== home).map((r) => `${r.name} ${lat(r)}`);
  return `${home.name} ${lat(home)}` + (others.length ? `（${others.join("，")}）` : "");
}

function routesSummary(st) {
  const { on, pending } = routeParts(st);
  const parts = [];
  if (on.length) parts.push("转发 " + on.join("、"));
  if (pending.length) parts.push(pending.join("、") + " 待批准");
  if (!parts.length) parts.push("未开启");
  if (st.accept_routes === false) parts.push("不使用其他设备的");
  return parts.join("；");
}

function renderRoutesHint(st) {
  const { on, pending } = routeParts(st);
  const hint = $("#routes-hint");
  if (pending.length) {
    hint.replaceChildren(h("span", { class: "pending" }, `${pending.join("、")} 等待批准：`), "在网页面板的设备列表中点“批准转发”。");
  } else if (on.length) {
    hint.textContent = `已批准，其他设备正在经本机访问 ${on.join("、")}。`;
  } else {
    hint.textContent = "保存后需要在网页面板中批准，转发才会生效。";
  }
}

function openRoutes(st) {
  $("#routes-input").value = (st.advertise_routes || []).join(", ");
  $("#routes-accept").checked = st.accept_routes !== false;
  $("#routes-error").textContent = "";
  renderRoutesHint(st);
  $("#routes-dlg").showModal();
  $("#routes-input").focus();
}

$("#routes-form").addEventListener("submit", async (e) => {
  if (e.submitter && e.submitter.value !== "save") return;
  e.preventDefault();
  const btn = $("#routes-save");
  btn.disabled = true;
  $("#routes-error").textContent = "";
  try {
    const r = await api("POST", "/prefs", { advertise: $("#routes-input").value, accept: $("#routes-accept").checked });
    const st = r.status;
    const { pending } = routeParts(st);
    $("#routes-dlg").close();
    toast(pending.length ? `已申请转发 ${pending.join("、")}，请在网页面板批准` : "已保存");
    refresh();
  } catch (err) {
    $("#routes-error").textContent = err.message;
  } finally {
    btn.disabled = false;
  }
});

// ---------- 版本与更新 ----------

function parseVer(v) {
  const m = /^v?(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.]+))?$/.exec(v || "");
  return m && { n: [+m[1], +m[2], +m[3]], pre: m[4] || "" };
}

// 比较版本号（不处理预发布标识的细节：有预发布标识的视为更旧）
function cmpVer(a, b) {
  const x = parseVer(a), y = parseVer(b);
  if (!x || !y) return 0;
  for (let i = 0; i < 3; i++) if (x.n[i] !== y.n[i]) return x.n[i] < y.n[i] ? -1 : 1;
  if (x.pre === y.pre) return 0;
  if (!x.pre) return 1;
  if (!y.pre) return -1;
  return x.pre < y.pre ? -1 : 1;
}

const HOW = {
  darwin: "下载后打开安装镜像，先在菜单栏退出 MeshNet，再把 MeshNet 拖到“应用程序”并选择“替换”，然后打开新版本。新版本会自动更新后台服务（需要输入一次管理员密码）。",
  windows: "下载后解压，先在托盘菜单里退出 MeshNet，用新文件覆盖旧文件夹，再打开 meshnet-gui.exe。打开后窗口会提示更新后台服务。",
  linux: "下载后解压，在终端运行 sudo ./meshnet install 完成更新。",
};

let appOS = "";
let updShowing = null;

function renderApp(r) {
  const a = r.app || {};
  appOS = a.os || appOS;
  $("#ver").textContent = a.version ? "版本 " + a.version : "";

  // 后台服务比窗口程序旧：通常是刚更新了应用，提示一并更新服务
  const st = r.status;
  const svcOld = r.running && st && parseVer(a.version) && parseVer(st.version) && cmpVer(st.version, a.version) < 0;
  $("#svc-old").hidden = !svcOld;
  if (svcOld) $("#svc-old-text").textContent = `后台服务还是 ${st.version}，窗口程序已经是 ${a.version}。`;

  // 自动更新：只有后台服务（系统服务）能安装更新
  const canAuto = !!(r.running && st && st.can_install);
  $("#autoupdate-wrap").hidden = !canAuto;
  if (canAuto && !autoBusy) $("#autoupdate").checked = !!st.auto_update;

  const u = a.update;
  $("#upd-banner").hidden = !u || a.prompt || $("#upd").open;
  if (u) $("#upd-banner-text").textContent = `新版本 ${u.version} 可以${installable(u) ? "安装" : "下载"}` + (a.skipped ? "（已跳过）" : "");
  if (u && a.prompt && updShowing !== u.version && !$("#upd").open) openUpdate(u, a.version);
  if (a.check_now) checkUpdate();
  if (a.ask_logout) setTimeout(logout, 300); // 托盘菜单点了“退出登录”：等窗口显示出来再确认
}

// installable 判断窗口程序能否自动安装 u（macOS / Windows，安装包带校验值）。
const installable = (u) => !!(u && u.url && u.sha256 && (appOS === "darwin" || appOS === "windows"));
let autoBusy = false;
let installing = false;
let updCurrent = null; // 更新对话框中显示的版本

function openUpdate(u, current) {
  updShowing = u.version;
  updCurrent = u;
  $("#upd-title").textContent = `MeshNet ${u.version} 可以更新了`;
  const bits = [`当前 ${current || "未知版本"}`];
  if (u.published_at) bits.push(fmtDate(u.published_at) + " 发布");
  if (u.size) bits.push(fmtBytes(u.size));
  $("#upd-sub").textContent = bits.join("，");
  $("#upd-force").hidden = !u.force;
  const notes = (u.notes || "").split("\n").map((l) => l.replace(/^\s*[-*•·]\s*/, "").trim()).filter(Boolean);
  $("#upd-notes").replaceChildren(...notes.map((l) => h("li", null, l)));
  if (installable(u)) {
    $("#upd-how").textContent = "点“立即安装”会下载新版本、校验后替换，后台服务也一起更新，完成后 MeshNet 自动重新打开，连接只会中断几秒。";
  } else {
    $("#upd-how").textContent = u.url ? (HOW[appOS] || "") : "这个版本还没有适合本机的安装包，点“下载更新”打开下载页。";
  }
  $("#upd-skip").hidden = !!u.force;
  $("#upd-download").textContent = installable(u) ? "立即安装" : u.url ? "下载更新" : "打开下载页";
  setInstalling(false);
  $("#upd").showModal();
  $("#upd-download").focus();
}

function fmtDate(t) {
  const d = new Date(t);
  if (!t || d.getFullYear() < 2000) return "";
  return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}-${String(d.getDate()).padStart(2, "0")}`;
}

function closeUpdate() {
  $("#upd").close();
  $("#upd-banner").hidden = false;
}

function setInstalling(on) {
  installing = on;
  for (const id of ["#upd-download", "#upd-later", "#upd-skip"]) $(id).disabled = on;
  if (on) $("#upd-download").textContent = "正在下载安装…";
}

$("#upd-download").addEventListener("click", async () => {
  if (!installable(updCurrent)) {
    closeUpdate();
    act(() => api("POST", "/update/download"), "已在浏览器中打开下载");
    return;
  }
  setInstalling(true);
  try {
    const r = await api("POST", "/update/install");
    if (r.manual) {
      setInstalling(false);
      closeUpdate();
      toast(`不能自动安装（${r.reason}），已在浏览器中打开下载`, true);
      return;
    }
    $("#upd-how").textContent = "安装完成，MeshNet 正在重新打开…";
    $("#upd-download").textContent = "正在重新打开…";
  } catch (e) {
    setInstalling(false);
    $("#upd-download").textContent = "重试";
    $("#upd-how").textContent = "安装失败：" + e.message;
  }
});
$("#upd-later").addEventListener("click", () => {
  closeUpdate();
  act(() => api("POST", "/update/later"));
});
$("#upd-skip").addEventListener("click", () => {
  closeUpdate();
  act(() => api("POST", "/update/skip"), "已跳过这个版本，有更新的版本时会再提示");
});
// Esc 关闭等同于“稍后”（安装中不能关闭）
$("#upd").addEventListener("cancel", (e) => {
  if (installing) {
    e.preventDefault();
    return;
  }
  $("#upd-banner").hidden = false;
  api("POST", "/update/later").catch(() => {});
});
$("#upd-banner-btn").addEventListener("click", () => {
  const a = last && last.app;
  if (a && a.update) openUpdate(a.update, a.version);
});

let checking = false;
async function checkUpdate() {
  if (checking) return;
  checking = true;
  const btn = $("#check-update");
  btn.textContent = "正在检查…";
  btn.disabled = true;
  try {
    const r = await api("POST", "/update/check");
    if (r.update) openUpdate(r.update, r.version);
    else toast(`已是最新版本 ${r.version}`);
  } catch (e) {
    toast(e.message, true);
  } finally {
    checking = false;
    btn.textContent = "检查更新";
    btn.disabled = false;
  }
}
$("#check-update").addEventListener("click", checkUpdate);

$("#svc-old-btn").addEventListener("click", () => {
  toast("请在系统弹出的窗口中输入管理员密码");
  act(() => api("POST", "/install"), "后台服务已更新");
});

// ---------- 操作 ----------

const up = () => act(() => api("POST", "/up"), "正在连接…");
const down = () => act(() => api("POST", "/down"), "已断开");
const login = () => act(() => api("POST", "/login"));
async function install() {
  toast("请在系统弹出的窗口中输入管理员密码");
  act(() => api("POST", "/install"), "后台服务已安装");
}

function logout() {
  const st = last && last.status;
  const who = st && st.user ? `账号 ${st.user} ` : "当前账号";
  if (confirm(`退出登录？本设备会从${who}的网络中移除。之后可以点“在浏览器中登录”，登录同一个或其他账号。`)) {
    act(() => api("POST", "/logout"), "已退出登录");
  }
}
$("#logout").addEventListener("click", logout);
$("#panel").addEventListener("click", () => {
  const server = (last && last.status && last.status.server) || (last && last.server) || "";
  act(() => api("POST", "/open", { url: server.replace(/\/+$/, "") + "/user/" }));
});
$("#autoupdate").addEventListener("change", async (e) => {
  autoBusy = true;
  try {
    await act(() => api("POST", "/autoupdate", { enabled: e.target.checked }),
      e.target.checked ? "已开启自动更新：发现新版本后自动安装" : "已关闭自动更新");
  } finally {
    autoBusy = false;
  }
});
$("#autostart").addEventListener("change", (e) => {
  act(() => api("POST", "/autostart", { enabled: e.target.checked }), e.target.checked ? "登录系统时会自动启动" : "已关闭自动启动");
});

async function refresh() {
  try {
    render(await api("GET", "/status"));
  } catch (e) {
    setPill("出错了", "bad");
  }
}

(async () => {
  try {
    const a = await api("GET", "/autostart");
    $("#autostart").checked = !!a.enabled;
    $("#autostart").disabled = !a.supported;
  } catch { /* 忽略 */ }
  refresh();
  setInterval(() => { if (!document.hidden) refresh(); }, 1500);
})();
