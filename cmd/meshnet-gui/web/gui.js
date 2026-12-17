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
  if ($("#settings").open && !$("#upd").open) {
    $("#settings-msg").textContent = msg;
    $("#settings-msg").classList.toggle("error", !!isError);
    return;
  }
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

const FEEDBACK_URL = "https://github.com/5ibug/meshnet/issues";
const OS = { darwin: "macOS", windows: "Windows", linux: "Linux", ios: "iOS", android: "Android", fnos: "飞牛 fnOS" };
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

function icon(name) {
  const ns = "http://www.w3.org/2000/svg";
  const svg = document.createElementNS(ns, "svg");
  const use = document.createElementNS(ns, "use");
  svg.setAttribute("class", "icon");
  svg.setAttribute("aria-hidden", "true");
  use.setAttribute("href", "/assets/icons.svg#" + name);
  svg.append(use);
  return svg;
}

function setPill(text, cls) {
  const p = $("#pill");
  if (p.textContent !== text) p.textContent = text;
  p.className = "pill " + (cls || "");
}

function button(text, primary, onclick) {
  return h("button", { class: "btn" + (primary ? " primary" : ""), onclick }, text);
}

function showNotice(title, text, action, code = "") {
  $("#running").hidden = true;
  $("#notice").hidden = false;
  $("#notice-title").textContent = title;
  $("#notice-text").textContent = text;
  $("#notice-code").hidden = !code;
  $("#notice-code").textContent = code;
  // 轮询时保留按钮焦点。
  const actions = $("#notice-actions");
  if (actions.textContent !== action.textContent) actions.replaceChildren(action);
}

function render(r) {
  const st = r.status;
  const prev = last?.status;
  last = r;
  renderApp(r);
  if (prev?.user !== st?.user || prev?.server !== st?.server) resetFilters();
  if (st?.state !== "running" && $("#routes-dlg").open) $("#routes-dlg").close();
  const user = st?.user || "";
  const server = st?.server || r.server || "";
  $("#user").textContent = user || "未登录";
  $("#server").textContent = server;
  if ($("#account").textContent !== user) {
    $("#account").replaceChildren(...(user ? [icon("person"), h("span", null, user)] : []));
  }
  $("#account").title = server;
  $("#logout").hidden = !st || st.state === "needs_login" || st.state === "logging_in";
  const loggedIn = !!(r.running && st && st.state !== "needs_login" && st.state !== "logging_in");
  $("#msg-btn").hidden = !loggedIn;
  $("#latency-btn").hidden = !(r.running && st?.state === "running");
  if (!loggedIn) $("#msg-badge").hidden = true;
  else renderMessagesBadge(st);
  if ($("#latency").open && st?.state !== "running") $("#latency").close();

  if (!r.running) {
    // Windows：服务已安装、正在启动（如自动更新后重新启动）时不需要管理员授权，等几秒即可
    if (r.service === "starting") {
      setPill("正在启动", "wait");
      showNotice("后台服务正在启动",
        "稍等几秒，MeshNet 会自动连接。如果一直停在这里，可以用管理员权限重新安装后台服务。",
        button("重新安装后台服务", false, install));
      return;
    }
    setPill("服务未运行", "bad");
    if (r.service === "stopped") {
      showNotice("后台服务已停止",
        "后台服务已安装，但没有运行，启动它需要管理员权限。" + (r.service_error ? `（${r.service_error}）` : ""),
        button("启动后台服务", true, install));
      return;
    }
    showNotice("启动后台服务",
      "MeshNet 需要后台服务来创建虚拟网卡。安装时需要管理员权限，之后服务会随系统自动启动。",
      button("安装并启动后台服务", true, install));
    return;
  }
  switch (st.state) {
    case "needs_login":
      setPill("未登录");
      showNotice("登录 MeshNet",
        "在浏览器中登录并批准这台电脑，即可连接同一账号下的其他设备。",
        button("在浏览器中登录", true, login));
      return;
    case "logging_in":
      setPill("等待批准", "wait");
      showNotice("确认设备授权",
        "请在浏览器中登录，核对下方授权码与网页显示的一致，再点击“批准登录”。",
        button("重新打开浏览器", true, () => openURL(last.status.auth_url)), st.auth_code);
      return;
    case "stopped":
      setPill("已断开");
      showNotice("网络已断开", "重新连接后，这台电脑就能与其他设备互相访问。", button("重新连接", true, up));
      return;
    case "starting":
      setPill(st.error ? "连接失败" : "正在连接", st.error ? "bad" : "wait");
      showNotice(st.error ? "连接失败，正在重试" : "正在连接网络…",
        st.error || "正在与服务器建立连接，稍后将自动显示设备列表。",
        button("断开连接", false, down));
      return;
  }

  setPill("已连接", "on");
  $("#notice").hidden = true;
  $("#running").hidden = false;
  $("#toggle").hidden = false;
  $("#self-name").textContent = st.self.name;
  setAddress($("#self-ip"), st.self.ip, "虚拟 IP");
  setAddress($("#self-dns"), st.dns_name, "域名");
  renderFacts(st);
  renderPeers();
}

function setAddress(el, value, label) {
  el.hidden = !value;
  if (!value || el.dataset.value === value) return;
  el.dataset.value = value;
  el.title = "复制" + label + " " + value;
  el.setAttribute("aria-label", el.title);
  el.replaceChildren(h("span", null, value), icon("copy"));
  el.onclick = () => copy(value);
}

let lastFacts = "";

function renderFacts(st) {
  const facts = $("#facts");
  const key = JSON.stringify([st.relay_connected, st.relays, st.nat, st.ipv6, st.portmap, routesSummary(st)]);
  if (key === lastFacts) return;
  lastFacts = key;
  const relayOpen = facts.querySelector("details")?.open;
  const factsList = [
    ["中继", relaySummary(st, relayOpen), !st.relay_connected],
    ["NAT", NAT[st.nat] || "探测中"],
    ["IPv6", st.ipv6 ? "可用" : "不可用"],
  ];
  if (st.portmap) factsList.push(["端口映射", st.portmap]);
  factsList.push(["子网路由", routesSummary(st)]);
  const routesButton = facts.querySelector("button") ||
    h("button", { class: "link", "aria-label": "设置子网路由", onclick: () => openRoutes(last.status) }, "设置");
  const focused = document.activeElement;
  facts.replaceChildren(...factsList.map(([key, value, bad]) =>
    h("div", null,
      h("dt", null, key, key === "子网路由" ? routesButton : null),
      h("dd", { class: bad ? "bad" : null }, value))));
  if (focused === routesButton) routesButton.focus({ preventScroll: true });
  if (focused.tagName === "SUMMARY") facts.querySelector("summary")?.focus({ preventScroll: true });
}

function resetFilters() {
  $("#query").value = "";
  $("#path").value = "all";
}

let lastPeers = "";
let lastMinute = 0;

function renderPeers() {
  const peers = last?.status?.peers || [];
  const online = peers.filter((p) => p.online).length;
  $("#peer-count").textContent = peers.length ? `共 ${peers.length} 台 · ${online} 台在线` : "";
  $("#peers-empty").hidden = peers.length > 0;
  $("#filters").hidden = !peers.length;
  const q = $("#query").value.trim().toLowerCase();
  const path = $("#path").value;
  const list = peers.filter((p) =>
    (path === "all" || (path === "idle" ? p.online && p.idle : p.path === path && !p.idle)) &&
    (!q || [p.name, p.dns_name, p.ip, OS[p.os] || p.os].some((v) => v?.toLowerCase().includes(q))));
  $("#no-results").hidden = !peers.length || list.length > 0;
  const container = $("#peers");
  // 状态轮询不应打断用户对地址的悬停和键盘操作。
  const key = JSON.stringify([list, pingResults, [...pinging]]);
  if (key === lastPeers && lastMinute === Math.floor(Date.now() / 60000)) return;
  lastPeers = key;
  lastMinute = Math.floor(Date.now() / 60000);
  const focused = container.contains(document.activeElement) ? document.activeElement.dataset.value : null;
  container.replaceChildren(...list.map(peerRow));
  if (focused) {
    const btn = [...container.querySelectorAll("button")].find((b) => b.dataset.value === focused);
    btn?.focus({ preventScroll: true });
  }
}

$("#query").addEventListener("input", renderPeers);
$("#path").addEventListener("change", renderPeers);
$("#clear-filters").addEventListener("click", () => {
  resetFilters();
  renderPeers();
  $("#query").focus();
});

function peerRow(p) {
  let via;
  if (p.path === "direct" && p.idle) {
    via = h("span", { class: "via idle", title: "一段时间没有流量，暂停探测，有流量时立即恢复" }, "空闲");
  } else if (p.path === "relay" && p.idle) {
    via = h("span", { class: "via idle", title: "没有流量。通信时会自动尝试直连" }, "空闲");
  } else if (p.path === "direct") {
    via = h("span", { class: "via direct", title: (p.addr || "") + (p.lan ? "（同一局域网）" : "") }, p.lan ? "局域网直连" : "直连");
  } else if (p.path === "relay") {
    via = h("span", { class: "via relay", title: p.addr ? `直连 ${p.addr} 丢包过多，暂走中继` : "经服务器中继" }, "中继");
  } else {
    via = h("span", { class: "via off" }, "离线");
  }
  const routes = (p.routes || []).map((r) => r.active
    ? h("span", { class: "peer-route" }, `转发 ${r.prefix}`)
    : h("span", { class: "peer-route unused" }, `转发 ${r.prefix}（未使用：${r.note || "未知原因"}）`));
  const ip = h("button", { class: "address" });
  const dns = h("button", { class: "address dns" });
  setAddress(ip, p.ip, "虚拟 IP");
  setAddress(dns, p.dns_name, "域名");
  const osIcon = { darwin: "laptop", linux: "relays", ios: "phone", android: "phone", fnos: "nas" }[p.os] || "devices";
  return h("li", { class: "peer" + (p.online ? "" : " off") },
    h("span", { class: "device-icon" }, icon(osIcon)),
    h("div", null, h("div", { class: "peer-name" }, p.name),
      h("div", { class: "muted" }, OS[p.os] || p.os), ...routes),
    h("div", { class: "peer-address" }, ip, dns),
    h("div", { class: "traffic" }, p.online ? [
      h("span", { title: "接收", "aria-label": "接收 " + fmtBytes(p.rx_bytes) }, icon("arrow"), fmtBytes(p.rx_bytes)),
      h("span", { class: "tx", title: "发送", "aria-label": "发送 " + fmtBytes(p.tx_bytes) }, icon("arrow"), fmtBytes(p.tx_bytes)),
    ] : fmtAgo(p.last_seen)),
    h("div", { class: "via-cell" }, via,
      p.path === "direct" && p.idle ? h("small", null, "上次" + (p.lan ? "局域网直连" : "直连")) : null,
      p.path === "direct" && !p.idle && p.latency_ms && !pingResults[p.ip] ? h("small", null, p.latency_ms.toFixed(1) + " ms") : null,
      p.loss_pct >= 1 ? h("small", null, "丢包 " + Math.round(p.loss_pct) + "%") : null,
      pingCell(p)));
}

// ---------- 子网路由 ----------

function routeParts(st) {
  const adv = st.advertise_routes || [];
  const approved = (st.self && st.self.routes) || [];
  return { on: adv.filter((r) => approved.includes(r)), pending: adv.filter((r) => !approved.includes(r)) };
}

// 中继：只有一个中继时显示"已连接"；有多个中继节点时显示常驻节点和延迟
function relaySummary(st, open) {
  if (!st.relay_connected) return "未连接";
  const rs = st.relays || [];
  if (!rs.length) return "已连接";
  const lat = (r) => (r.latency_ms > 0 ? `${Math.round(r.latency_ms)} ms` : "测速中");
  const home = rs.find((r) => r.home) || rs[0];
  const others = rs.filter((r) => r !== home).map((r) => `${r.name} ${lat(r)}`);
  const summary = `${home.name} ${lat(home)}`;
  if (!others.length) return summary;
  return h("details", { open }, h("summary", { title: "展开其他中继节点" }, summary),
    others.map((label) => h("p", null, label)));
}

function routesSummary(st) {
  const { on, pending } = routeParts(st);
  const parts = [];
  if (on.length) parts.push("转发 " + on.join("、"));
  if (pending.length) parts.push(pending.join("、") + " 待批准");
  if (!parts.length) parts.push("未开启");
  if (st.accept_routes === false) parts.push("不接收其他路由");
  return parts.join("；");
}

function renderRoutesHint(st) {
  const { on, pending } = routeParts(st);
  const hint = $("#routes-hint");
  if (pending.length) {
    hint.replaceChildren(h("span", { class: "pending" }, `${pending.join("、")} 等待批准：`), "在网页控制台的设备列表中点“批准转发”。");
  } else if (on.length) {
    hint.textContent = `已批准，其他设备正在经本机访问 ${on.join("、")}。`;
  } else {
    hint.textContent = "保存后需要在网页控制台中批准，转发才会生效。";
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
    toast(pending.length ? `已申请转发 ${pending.join("、")}，请在网页控制台批准` : "已保存");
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
  windows: "下载安装程序后运行，它会关闭正在运行的 MeshNet、替换旧版本并更新后台服务（需要确认一次管理员权限），完成后自动打开新版本。",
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

// ---------- 延迟检测 ----------

const pingResults = {}; // 虚拟 IP -> 最近一次检测结果
const pinging = new Set();

function pingSummary(r) {
  if (r.error) return r.error;
  if (!r.recv) return `超时，丢包 100%`;
  return `${r.avg_ms.toFixed(1)} ms` + (r.loss_pct >= 1 ? ` · 丢包 ${Math.round(r.loss_pct)}%` : "");
}

function pathLabel(path, lan, relay) {
  if (path === "direct") return lan ? "局域网直连" : "直连";
  if (path === "relay") return relay ? `中继（${relay}）` : "中继";
  return "离线";
}

function pingCell(p) {
  if (!p.online) return null;
  const ip = p.ip;
  const r = pingResults[ip];
  const busy = pinging.has(ip);
  return [
    r && !busy ? h("small", { class: "ping-res" + (r.recv ? "" : " bad"), title: r.rtts?.map((v) => (v < 0 ? "超时" : v.toFixed(1) + " ms")).join("  ") }, pingSummary(r)) : null,
    h("button", { class: "ping-btn", disabled: busy || null, "aria-label": `检测到 ${p.name} 的延迟`, onclick: () => pingPeer(ip) },
      icon("pulse"), busy ? "检测中…" : r ? "重新检测" : "测延迟"),
  ];
}

async function pingPeer(ip) {
  if (pinging.has(ip)) return;
  pinging.add(ip);
  renderPeers();
  renderLatencyMine();
  try {
    pingResults[ip] = await api("POST", "/ping", { peer: ip, count: 5 });
  } catch (e) {
    pingResults[ip] = { error: e.message, recv: 0, rtts: [] };
  } finally {
    pinging.delete(ip);
    renderPeers();
    renderLatencyMine();
  }
}

function renderLatencyMine() {
  if (!$("#latency").open) return;
  const peers = (last?.status?.peers || []).filter((p) => p.online);
  $("#ping-all").disabled = !peers.length || peers.every((p) => pinging.has(p.ip));
  if (!peers.length) {
    $("#lat-mine").replaceChildren(h("li", { class: "lat-empty" }, "没有在线的其他设备"));
    return;
  }
  $("#lat-mine").replaceChildren(...peers.map((p) => {
    const r = pingResults[p.ip];
    const busy = pinging.has(p.ip);
    const val = busy ? "检测中…" : r ? pingSummary(r) : "—";
    const path = r && !r.error ? pathLabel(r.path, r.lan, r.relay) : pathLabel(p.path, p.lan);
    const detail = r && !busy && r.rtts?.length
      ? `${path} · 最小 ${r.min_ms.toFixed(1)} / 最大 ${r.max_ms.toFixed(1)} ms · 收到 ${r.recv}/${r.sent}`
      : path + (p.path === "direct" && p.latency_ms ? ` · 上次测得 ${p.latency_ms.toFixed(1)} ms` : "");
    return h("li", { class: "lat-row" },
      h("span", { class: "lat-name" }, p.name),
      h("span", { class: "lat-val" + (r && !r.recv && !busy ? " bad" : "") }, val),
      h("span", { class: "lat-sub" }, detail));
  }));
}

async function renderLatencyOthers() {
  const list = $("#lat-others");
  try {
    const d = await api("GET", "/links");
    const self = last?.status?.self?.name;
    const names = Object.fromEntries((d.devices || []).map((x) => [x.id, x.name]));
    const links = (d.links || []).filter((l) => names[l.from] !== self && names[l.to] !== self);
    if (!links.length) {
      list.replaceChildren(h("li", { class: "lat-empty" }, "没有其他在线设备之间的连接数据"));
      return;
    }
    list.replaceChildren(...links.map((l) => {
      const path = l.direct ? (l.lan ? "局域网直连" : "直连") : l.relay ? `中继（${l.relay}）` : "中继";
      const val = l.latency_ms ? `${l.latency_ms.toFixed(1)} ms` : "—";
      const bits = [path];
      if (l.loss_pct >= 1) bits.push(`丢包 ${Math.round(l.loss_pct)}%`);
      if (l.idle) bits.push("空闲（上次测得）");
      bits.push(fmtClock(l.updated) + " 上报");
      return h("li", { class: "lat-row" },
        h("span", { class: "lat-name" }, names[l.from] || "?", h("span", { class: "arrow" }, "→"), names[l.to] || "?"),
        h("span", { class: "lat-val " + (l.direct ? "direct" : "relay") }, val),
        h("span", { class: "lat-sub" }, bits.join(" · ")));
    }));
  } catch (e) {
    list.replaceChildren(h("li", { class: "lat-empty" }, "无法获取：" + e.message));
  }
}

function fmtClock(t) {
  const d = new Date(t);
  if (!t || d.getFullYear() < 2000) return "";
  return `${String(d.getHours()).padStart(2, "0")}:${String(d.getMinutes()).padStart(2, "0")}`;
}

$("#latency-btn").addEventListener("click", () => {
  $("#toast").classList.remove("show");
  $("#lat-others").replaceChildren(h("li", { class: "lat-empty" }, "正在获取…"));
  $("#latency").showModal();
  renderLatencyMine();
  renderLatencyOthers();
});
$("#close-latency").addEventListener("click", () => $("#latency").close());
$("#ping-all").addEventListener("click", async () => {
  const peers = (last?.status?.peers || []).filter((p) => p.online);
  // 依次检测，避免同时发出太多探测包影响结果
  for (const p of peers) await pingPeer(p.ip);
  renderLatencyOthers();
});

// ---------- 消息中心 ----------

let popupShowing = 0;

function renderMessagesBadge(st) {
  const n = st.unread || 0;
  const badge = $("#msg-badge");
  badge.hidden = !n;
  badge.textContent = n > 99 ? "99+" : String(n);
  $("#msg-btn").title = n ? `消息中心（${n} 条未读）` : "消息中心";
  $("#msg-btn").setAttribute("aria-label", $("#msg-btn").title);
  const p = (st.popups || [])[0];
  if (p && !popupShowing && !$("#upd").open && !$("#confirm-logout").open) showPopup(p);
}

function showPopup(m) {
  popupShowing = m.id;
  $("#popup-title").textContent = m.title;
  $("#popup-time").textContent = "公告 · " + fmtDate(m.time) + " " + fmtClock(m.time);
  $("#popup-body").textContent = m.body || "";
  $("#popup-error").textContent = "";
  for (const d of ["#settings", "#msgs", "#latency", "#doctor", "#routes-dlg"]) if ($(d).open) $(d).close();
  $("#popup").showModal();
  $("#popup-ok").focus();
}

async function ackPopup() {
  const id = popupShowing;
  const btn = $("#popup-ok");
  btn.disabled = true;
  try {
    await api("POST", "/messages/read", { ids: [id] });
    $("#popup").close();
    popupShowing = 0;
    refresh();
  } catch (e) {
    $("#popup-error").textContent = "没有保存已读状态：" + e.message;
  } finally {
    btn.disabled = false;
  }
}

$("#popup-ok").addEventListener("click", ackPopup);
// Esc 不关闭强制公告：需要点“知道了”确认
$("#popup").addEventListener("cancel", (e) => e.preventDefault());

async function openMessages() {
  $("#toast").classList.remove("show");
  const list = $("#msg-list");
  const status = $("#msgs-status");
  status.textContent = "正在获取…";
  list.replaceChildren();
  $("#msgs").showModal();
  try {
    const d = await api("GET", "/messages");
    const msgs = d.messages || [];
    status.textContent = "";
    if (!msgs.length) {
      list.replaceChildren(h("li", { class: "msg-empty" }, "还没有消息"));
      return;
    }
    list.replaceChildren(...msgs.map((m) => h("li", { class: "msg" + (m.read ? "" : " unread") },
      h("div", { class: "msg-head" },
        m.kind === "popup" ? h("span", { class: "msg-kind" }, "公告") : null,
        h("strong", null, m.title),
        h("time", { datetime: m.time }, fmtDate(m.time))),
      m.body ? h("p", null, m.body) : null)));
    // 打开消息中心即视为已读（列表里仍保留这次打开时的未读标记）
    // 强制公告由弹窗确认；注意 ids 为空表示全部已读，所以没有要标记的就不请求
    const ids = msgs.filter((m) => !m.read && m.kind !== "popup").map((m) => m.id);
    if (ids.length) {
      await api("POST", "/messages/read", { ids });
      refresh();
    }
  } catch (e) {
    status.textContent = "无法获取消息：" + e.message;
  }
}

$("#msg-btn").addEventListener("click", openMessages);
$("#close-msgs").addEventListener("click", () => $("#msgs").close());
$("#feedback").addEventListener("click", () => openURL(FEEDBACK_URL));

// ---------- 操作 ----------

const up = () => act(() => api("POST", "/up"), "正在连接…");
const down = () => act(() => api("POST", "/down"), "已断开");
const login = () => act(() => api("POST", "/login"));
async function install() {
  toast("请在系统弹出的窗口中输入管理员密码");
  act(() => api("POST", "/install"), "后台服务已安装");
}

$("#preferences").addEventListener("click", () => {
  $("#toast").classList.remove("show");
  $("#settings-msg").textContent = "";
  $("#settings").showModal();
});
$("#close-settings").addEventListener("click", () => $("#settings").close());
$("#toggle").addEventListener("click", down);

function logout() {
  const st = last && last.status;
  const who = st && st.user ? `账号 ${st.user}` : "当前账号";
  const dialog = $("#confirm-logout");
  if (dialog.open) return;
  $("#logout-text").textContent = `本机会从${who} 的网络中移除。之后可以重新登录或切换账号。`;
  dialog.returnValue = "";
  dialog.showModal();
}
$("#confirm-logout").addEventListener("close", (e) => {
  if (e.target.returnValue !== "logout") return;
  $("#settings").close();
  act(() => api("POST", "/logout"), "已退出登录");
});
$("#logout").addEventListener("click", logout);

function openURL(url) {
  act(() => api("POST", "/open", { url }));
}

function openSite(path) {
  const server = last?.status?.server || last?.server;
  if (!server) return toast("暂时无法获取服务器地址", true);
  openURL(server.replace(/\/+$/, "") + path);
}

$("#panel").addEventListener("click", () => openSite("/user/"));

// ---------- 网络诊断 ----------

const DOCTOR_LABEL = { ok: "正常", warn: "注意", fail: "故障", info: "参考", skip: "未检查" };
let doctorText = "";

async function runDoctor() {
  const sum = $("#doctor-sum");
  const list = $("#doctor-list");
  sum.className = "loading";
  sum.textContent = "正在检查…";
  $("#doctor-msg").textContent = "";
  $("#doctor-rerun").disabled = $("#doctor-copy").disabled = true;
  list.replaceChildren();
  try {
    const r = await api("GET", "/doctor");
    doctorText = r.text;
    const checks = r.report.checks;
    const fails = checks.filter((c) => c.level === "fail").length;
    const warns = checks.filter((c) => c.level === "warn").length;
    sum.className = fails ? "fail" : warns ? "warn" : "ok";
    sum.textContent = fails ? `发现 ${fails} 个问题${warns ? `，${warns} 项需要留意` : ""}。`
      : warns ? `可以正常使用，${warns} 项需要留意。` : "一切正常。";
    list.replaceChildren(...checks.map((c) => h("li", { class: "check " + c.level },
      h("span", { class: "check-mark pill" }, DOCTOR_LABEL[c.level] || "参考"),
      h("div", { class: "check-body" },
        h("div", { class: "check-head" }, h("strong", null, c.name), h("span", null, c.summary)),
        (c.details || []).length ? h("ul", { class: "check-details" }, c.details.map((d) => h("li", null, d))) : null,
        c.hint ? h("p", { class: "check-hint" }, h("strong", null, "建议"), c.hint) : null))));
    $("#doctor-copy").disabled = false;
  } catch (e) {
    sum.className = "fail";
    sum.textContent = "诊断没有完成：" + e.message;
  } finally {
    $("#doctor-rerun").disabled = false;
  }
}

$("#doctor-btn").addEventListener("click", () => {
  $("#toast").classList.remove("show");
  $("#doctor").showModal();
  runDoctor();
});
$("#doctor-rerun").addEventListener("click", runDoctor);
$("#doctor-close").addEventListener("click", () => $("#doctor").close());
$("#doctor-copy").addEventListener("click", async () => {
  try {
    await api("POST", "/copy", { text: doctorText });
    $("#doctor-msg").classList.remove("error");
    $("#doctor-msg").textContent = "已复制诊断报告，可以直接发给管理员。报告里没有密码、密钥和公网 IP。";
  } catch (e) {
    $("#doctor-msg").classList.add("error");
    $("#doctor-msg").textContent = e.message;
  }
});
$("#download").addEventListener("click", () => openSite("/#download"));
$("#autoupdate").addEventListener("change", async (e) => {
  autoBusy = true;
  e.target.disabled = true;
  try {
    await act(() => api("POST", "/autoupdate", { enabled: e.target.checked }),
      e.target.checked ? "已开启自动更新：发现新版本后自动安装" : "已关闭自动更新");
  } finally {
    autoBusy = false;
    e.target.disabled = false;
  }
});
$("#autostart").addEventListener("change", (e) => {
  const input = e.target;
  input.disabled = true;
  api("POST", "/autostart", { enabled: input.checked }).then(() => {
    toast(input.checked ? "登录系统时会自动启动" : "已关闭自动启动");
  }).catch((err) => {
    input.checked = !input.checked;
    toast(err.message, true);
  }).finally(() => { input.disabled = false; });
});

async function refresh() {
  try {
    render(await api("GET", "/status"));
  } catch (e) {
    setPill("状态不可用", "bad");
    showNotice("无法读取网络状态", e.message, button("重试", true, refresh));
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
