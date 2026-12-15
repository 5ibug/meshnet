// MeshNet 网页公共代码（管理后台与用户面板共用；原生 JS，无构建步骤）
// 安全约定：所有来自服务器的数据（设备名、账号名等）一律通过 textContent 写入页面，不使用 innerHTML。
"use strict";

const $ = (sel) => document.querySelector(sel);
const SVG_NS = "http://www.w3.org/2000/svg";

// ---------- 工具 ----------

function h(tag, attrs, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === false || v == null) continue;
    if (k === "class") el.className = v;
    else if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
    else el.setAttribute(k, v === true ? "" : v);
  }
  for (const c of children.flat()) {
    if (c == null || c === false) continue;
    el.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return el;
}

function s(tag, attrs, ...children) {
  const el = document.createElementNS(SVG_NS, tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v != null) el.setAttribute(k, v);
  }
  for (const c of children.flat()) {
    if (c == null) continue;
    el.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return el;
}

function fmtBytes(n) {
  if (!n) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let i = 0;
  while (n >= 1024 && i < units.length - 1) { n /= 1024; i++; }
  return (i === 0 ? n : n.toFixed(n < 10 ? 1 : 0)) + " " + units[i];
}

function pad(n) { return String(n).padStart(2, "0"); }

function fmtTime(t) {
  const d = new Date(t);
  return `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

function fmtDate(t) {
  const d = new Date(t);
  if (!t || d.getFullYear() < 2000) return "—";
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`;
}

function fmtAgo(t) {
  const d = new Date(t);
  if (!t || d.getFullYear() < 2000) return "从未";
  const sec = Math.max(0, (Date.now() - d.getTime()) / 1000);
  if (sec < 60) return "刚刚";
  if (sec < 3600) return Math.floor(sec / 60) + " 分钟前";
  if (sec < 86400) return Math.floor(sec / 3600) + " 小时前";
  if (sec < 86400 * 30) return Math.floor(sec / 86400) + " 天前";
  return fmtDate(t);
}

function natName(n) {
  return { none: "无（公网 IP）", easy: "锥型，易打洞", hard: "对称型，难打洞" }[n] || "未知";
}

// cmpVer 比较两个版本号（如 0.6.0、0.6.0-rc1），a 较新返回正数；无法解析返回 0。
function cmpVer(a, b) {
  const parse = (v) => {
    const m = /^v?(\d+)\.(\d+)\.(\d+)(-.+)?$/.exec(v || "");
    return m && { n: [+m[1], +m[2], +m[3]], pre: m[4] || "" };
  };
  const x = parse(a), y = parse(b);
  if (!x || !y) return 0;
  for (let i = 0; i < 3; i++) if (x.n[i] !== y.n[i]) return x.n[i] - y.n[i];
  if (x.pre === y.pre) return 0;
  if (!x.pre) return 1;
  if (!y.pre) return -1;
  return x.pre < y.pre ? -1 : 1;
}

const OS_NAMES = { darwin: "macOS", windows: "Windows", linux: "Linux", ios: "iOS", android: "Android", fnos: "飞牛 fnOS" };
// 设备图标：手机、NAS，其余是电脑
const deviceIcon = (os) => ({ ios: "phone", android: "phone", fnos: "nas" })[os] || "devices";
const osName = (os) => OS_NAMES[os] || os || "未知系统";

let toastTimer;
function toast(msg, isError) {
  const t = $("#toast");
  t.textContent = msg;
  t.classList.toggle("error", !!isError);
  t.classList.add("show");
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => t.classList.remove("show"), isError ? 5000 : 2500);
}


// ---------- 对话框 ----------

function ask({ title, text, ok, danger, input }) {
  const dlg = $("#dialog");
  $("#dialog-title").textContent = title;
  $("#dialog-text").textContent = text || "";
  $("#dialog-text").hidden = !text;
  $("#dialog-error").textContent = "";
  const okBtn = $("#dialog-ok");
  okBtn.textContent = ok;
  okBtn.className = "btn " + (danger ? "btn-danger" : "btn-primary");
  const label = $("#dialog-input-label");
  const field = $("#dialog-input");
  label.hidden = !input;
  if (input) {
    $("#dialog-input-name").textContent = input.label;
    field.type = input.type || "text";
    field.value = input.value || "";
    field.autocomplete = input.type === "password" ? "new-password" : "off";
  }
  return new Promise((resolve) => {
    const onClose = () => {
      dlg.removeEventListener("close", onClose);
      okBtn.removeEventListener("click", onOk);
      if (dlg.returnValue !== "ok") return resolve(null);
      resolve(input ? field.value : true);
    };
    const onOk = (e) => {
      if (!input) return;
      const v = field.value.trim();
      const min = input.minlength || 1;
      if (v.length < min) {
        e.preventDefault();
        $("#dialog-error").textContent = min > 1 ? `至少 ${min} 个字符` : "不能为空";
        field.focus();
      }
    };
    dlg.addEventListener("close", onClose);
    okBtn.addEventListener("click", onOk);
    dlg.returnValue = "";
    dlg.showModal();
    if (input) { field.focus(); field.select(); }
  });
}


// ---------- 子网路由 ----------
// 两个页面都有 api(method, path, body) 与 act(fn, okMsg)，路径相对各自的接口前缀。

function routeState(d) {
  const approved = d.approved_routes || [];
  const pending = (d.routes || []).filter((r) => !approved.includes(r));
  return { approved, pending };
}

// routesInfo 返回设备名下方的子网路由说明；设备没有申请转发时返回空。
function routesInfo(d) {
  const { approved, pending } = routeState(d);
  if (!approved.length && !pending.length) return "";
  return h("span", { class: "cell-sub routes" },
    approved.length ? h("span", { class: "route-on" }, "转发局域网 " + approved.join("、")) : "",
    approved.length && pending.length ? "；" : "",
    pending.length ? h("span", { class: "route-pending" }, "申请转发 " + pending.join("、") + "，待批准") : "");
}

// routesAction 返回“批准转发 / 停用转发”按钮；设备没有申请转发时返回空。
function routesAction(d) {
  const { approved, pending } = routeState(d);
  if (pending.length) {
    return h("button", { class: "btn-text", onclick: async () => {
      const ok = await ask({
        title: `允许 ${d.name} 转发局域网？`,
        text: `同一账号下的其他设备将可以经 ${d.name} 访问 ${pending.join("、")} 中的设备（如 NAS、打印机、路由器管理页）。\n只批准你信任的设备。`,
        ok: "批准转发",
      });
      if (ok) act(() => api("PUT", "/devices/" + encodeURIComponent(d.id) + "/routes", { approved: d.routes }),
        `已批准 ${d.name} 转发 ${d.routes.join("、")}`);
    } }, "批准转发");
  }
  if (approved.length) {
    return h("button", { class: "btn-text", onclick: async () => {
      const ok = await ask({
        title: `停用 ${d.name} 的子网路由？`,
        text: `其他设备将不能再经 ${d.name} 访问 ${approved.join("、")}。设备的申请会保留，之后可以重新批准。`,
        ok: "停用转发", danger: true,
      });
      if (ok) act(() => api("PUT", "/devices/" + encodeURIComponent(d.id) + "/routes", { approved: [] }), `已停用 ${d.name} 的子网路由`);
    } }, "停用转发");
  }
  return "";
}

// ---------- 控制台公共组件 ----------

function icon(name) {
  return s("svg", { class: "icon", "aria-hidden": "true" }, s("use", { href: "/assets/icons.svg#" + name }));
}

function setExpanded(button, expanded) {
  document.getElementById(button.getAttribute("aria-controls")).hidden = !expanded;
  button.setAttribute("aria-expanded", String(expanded));
}

for (const button of document.querySelectorAll("button[aria-controls]")) {
  const target = document.getElementById(button.getAttribute("aria-controls"));
  button.addEventListener("click", () => {
    setExpanded(button, target.hidden);
    if (target.hidden) return;
    target.querySelector("input")?.focus();
    target.scrollIntoView({ block: "nearest" });
  });
  target.addEventListener("reset", () => setExpanded(button, false));
}

async function copyValue(value, label) {
  try {
    await navigator.clipboard.writeText(value);
    toast("已复制" + label);
  } catch {
    toast("无法访问剪贴板，请手动选择并复制", true);
  }
}

function address(value, label) {
  return h("span", { class: "address" }, value,
    h("button", { type: "button", title: "复制" + label, "aria-label": "复制" + value,
      onclick: () => copyValue(value, label) }, icon("copy")));
}

// 窄屏时每行独立显示，字段名始终与表头一致。
function replaceRows(body, rows) {
  const headers = body.closest("table").tHead.rows[0].cells;
  for (const row of rows) {
    for (const cell of row.cells) cell.dataset.label = headers[cell.cellIndex].textContent;
  }
  body.replaceChildren(...rows);
}

// ---------- 设备列表 ----------

let lastDevices = [];

function resetDevices() {
  lastDevices = [];
  $("#device-filter").value = "";
  $("#device-status").value = "all";
  $("#devices-table").hidden = true;
  $("#device-rows").replaceChildren();
  $("#device-count").textContent = "";
}

function renderDeviceList(devices) {
  lastDevices = devices;
  const online = devices.filter((d) => d.online).length;
  $("#device-count").textContent = `共 ${devices.length} 台 · ${online} 台在线`;
  $("#devices-table").hidden = false;
  filterDevices();
}

function filterDevices() {
  const q = $("#device-filter").value.trim().toLowerCase();
  const status = $("#device-status").value;
  const list = lastDevices.filter((d) => {
    if (status !== "all" && d.online !== (status === "online")) return false;
    return !q || [d.name, d.user, d.ip, d.dns_name, osName(d.os)].some((v) => v?.toLowerCase().includes(q));
  });
  $("#devices-empty").hidden = list.length > 0;
  $("#devices-empty").textContent = lastDevices.length ? "没有符合条件的设备。" : "还没有设备加入网络。";
  replaceRows($("#device-rows"), list.map(deviceRow));
}

$("#device-filter").addEventListener("input", filterDevices);
$("#device-status").addEventListener("change", filterDevices);

function deviceIdentity(d, showVersion = false) {
  const os = osName(d.os) + (showVersion && d.version ? " · v" + d.version : "");
  return h("td", null, h("div", { class: "device-name" }, icon(deviceIcon(d.os)),
    h("div", null, h("strong", null, d.name), h("span", { class: "cell-sub" }, os),
      d.dns_name ? address(d.dns_name, "域名") : null, routesInfo(d))));
}

function connectionInfo(d) {
  if (!d.online) return h("span", { class: "cell-sub" }, "—");
  const links = d.peers.map((p) =>
    h("span", {
      class: "via " + (p.idle ? "idle" : p.direct ? "direct" : "relay"),
      title: p.idle ? (p.direct ? `一段时间没有流量，暂停探测。上次是${pathName(true, p.lan)}${p.addr ? " " + p.addr : ""}，有流量时立即恢复` : "没有流量。通信时会自动尝试直连")
        : p.direct ? (p.addr || "点对点直连") + (p.lan ? "（同一局域网）" : "")
        : (p.addr ? `直连 ${p.addr} 丢包过多，暂走中继` : "未能打通直连，经服务器中继"),
    },
      `${pathName(p.direct, p.lan, p.idle)} ${p.name}`,
      p.direct && !p.idle && p.latency_ms ? `  ${Math.round(p.latency_ms)} ms` : "",
      p.loss_pct >= 1 ? `  丢包 ${Math.round(p.loss_pct)}%` : "",
      p.copies > 1 ? `  ×${p.copies} 发包` : ""));
  const info = [
    d.nat && "NAT：" + natName(d.nat), d.ipv6 && "IPv6 可用",
    d.portmap && "端口映射 " + d.portmap, d.home_relay && "常驻中继 " + d.home_relay,
  ].filter(Boolean);
  return h("div", { class: "via-list" },
    links.length ? links : h("span", { class: "cell-sub" }, d.endpoints.length ? "暂无其他在线设备" : "客户端未上报（旧版本）"),
    info.length ? h("span", { class: "cell-sub" }, info.join("，")) : null);
}

// ---------- 网络拓扑 ----------
// 用户后台画自己的设备，管理后台按账号查看。同一账号的设备才互通，所以一张图只画一个账号。

// linkPairs 把设备互相上报的对端状态合并成设备对：两端都在线才算；
// 任一方报告直连即算直连，延迟取较小值，丢包取较大值。
function linkPairs(devs) {
  const byId = new Map(devs.map((d) => [d.id, d]));
  const pairs = new Map();
  for (const d of devs) {
    if (!d.online) continue;
    for (const p of d.peers || []) {
      const o = byId.get(p.id);
      if (!o || !o.online) continue;
      const [a, b] = d.id < o.id ? [d, o] : [o, d];
      const k = a.id + "|" + b.id;
      let l = pairs.get(k);
      if (!l) pairs.set(k, l = { a, b, direct: false, active: false, lan: false, latency: 0, loss: 0, addr: "" });
      if (p.direct) l.direct = true;
      if (!p.idle) l.active = true; // 任一方有流量（直连或中继）
      if (p.direct && p.lan) l.lan = true;
      if (p.latency_ms && (!l.latency || p.latency_ms < l.latency)) l.latency = p.latency_ms;
      l.loss = Math.max(l.loss, p.loss_pct || 0);
      if (p.addr && !l.addr) l.addr = p.addr;
    }
  }
  for (const l of pairs.values()) l.idle = !l.active;
  return [...pairs.values()].sort((x, y) => (x.direct - y.direct) || x.a.name.localeCompare(y.a.name));
}

// pathName 是连接方式的名称：局域网直连、直连、中继；空闲（没有流量，暂停探测）时为「空闲」。
function pathName(direct, lan, idle) {
  if (idle) return "空闲";
  return direct ? (lan ? "局域网直连" : "直连") : "中继";
}

// linkText 是一对设备连接状态的简短说明，例如「局域网直连，3 ms」「中继，丢包 8%」「空闲，上次局域网直连」。
function linkText(l) {
  if (l.idle) return l.direct ? "空闲，上次" + pathName(true, l.lan) : "空闲";
  return [pathName(l.direct, l.lan),
    l.latency ? Math.round(l.latency) + " ms" : "",
    l.loss >= 1 ? `丢包 ${Math.round(l.loss)}%` : ""].filter(Boolean).join("，");
}

// 中文和较宽的拉丁字母占两格，完整名称放在提示里。
function shortName(name, width) {
  let used = 0, prefix = "";
  for (const ch of name) {
    used += ch.charCodeAt(0) > 255 || /[MWmw@%]/.test(ch) ? 2 : 1;
    if (used > width) return prefix + "…";
    prefix += ch;
  }
  return name;
}

// 少量设备分两排摆放；更多设备沿两侧弧线等距排列，名称和 IP 朝外。
function drawTopology(svg, devs, links) {
  svg.replaceChildren();
  const n = devs.length;
  if (!n) return;
  const legend = svg.closest(".topo").querySelector(".legend");
  // 直连（含空闲但直连过的）、中继（正在经中继通信）、空闲（没有流量也没直连过）
  const direct = links.filter((l) => l.direct).length;
  const idle = links.filter((l) => !l.direct && l.idle).length;
  legend.querySelector(".count-direct").textContent = direct;
  legend.querySelector(".count-relay").textContent = links.length - direct - idle;
  const idleCount = legend.querySelector(".count-idle");
  if (idleCount) {
    idleCount.textContent = idle;
    idleCount.closest("li").hidden = !idle;
  }
  legend.querySelector(".count-offline").textContent = devs.filter((d) => !d.online).length;

  const compact = n <= 4;
  const width = compact ? 390 : 520;
  const rows = Math.floor((n - 1) / 2);
  const hasBottom = n % 2 === 0;
  const span = Math.max(108, (rows - 1) * 60);
  const height = n <= 2 ? 138 : compact ? 276 : 130 + span + (hasBottom ? 130 : 50);
  const dense = links.length > 8;
  svg.setAttribute("viewBox", `0 0 ${width} ${height}`);
  svg.classList.toggle("compact", compact);
  svg.classList.toggle("dense", dense);
  const pos = new Map();
  devs.forEach((d, i) => {
    if (compact) {
      const top = n >= 3 && i < n - 2;
      const single = n === 1 || (n === 3 && top);
      const left = i === 0 || i === n - 2;
      const x = single ? width / 2 : left ? 78 : width - 78;
      const y = n <= 2 ? 48 : top ? 76 : height - 76;
      pos.set(d.id, { x, y, top });
    } else if (i === 0 || (hasBottom && i === n / 2)) {
      pos.set(d.id, { x: width / 2, y: i === 0 ? 76 : height - 76, top: i === 0 });
    } else {
      const side = i <= rows ? 1 : -1;
      const t = (Math.min(i, n - i) - 1) / (rows - 1);
      const x = width / 2 + side * (96 + 23 * Math.sin(t * Math.PI));
      pos.set(d.id, { x, y: 130 + t * span, side });
    }
  });

  const lines = s("g"), labels = s("g"), nodes = s("g");
  const badges = [];
  for (const l of links) {
    const a = pos.get(l.a.id), b = pos.get(l.b.id);
    if (!a || !b) continue;
    const tip = `${l.a.name} ⇄ ${l.b.name}：${linkText(l)}`;
    lines.append(s("line", { x1: a.x, y1: a.y, x2: b.x, y2: b.y, class: l.direct ? "link-direct" : l.idle ? "link-idle" : "link-relay" },
      s("title", null, tip)));
    // 密集图只标注中继，避免大量延迟标签遮挡连线。
    if (n > 8 || (l.direct && (dense || (!l.latency && !l.idle)))) continue;
    const text = l.idle ? "空闲" : l.direct ? Math.round(l.latency) + " ms" : "中继";
    // 交叉连线的中点可能重合。沿线错开标签，放不下时仍可在明细中查看。
    const w = l.direct && !l.idle ? 16 + text.length * 7 : 46;
    const diagonal = n === 4 && a.x !== b.x && a.y !== b.y;
    for (const t of diagonal ? [.32, .68] : [.5, .32, .68]) {
      const x = a.x + (b.x - a.x) * t, y = a.y + (b.y - a.y) * t;
      if (badges.some((p) => Math.abs(p.x - x) < (p.w + w) / 2 + 5 && Math.abs(p.y - y) < 29)) continue;
      if ([...pos.values()].some((p) => Math.abs(p.x - x) < w / 2 + 24 && Math.abs(p.y - y) < 36)) continue;
      badges.push({ x, y, w });
      labels.append(s("g", { class: "link-badge " + (l.idle ? "idle" : l.direct ? "direct" : "relay"), transform: `translate(${x} ${y})` },
        s("title", null, tip), s("rect", { x: -w / 2, y: -12, width: w, height: 24, rx: 12 }),
        s("text", { class: "link-label", y: 4, "text-anchor": "middle" }, text)));
      break;
    }
  }

  for (const d of devs) {
    const { x, y, side, top } = pos.get(d.id);
    const tip = [`${d.name}（${osName(d.os)}）`, `虚拟 IP ${d.ip}`,
      d.online ? "在线" : "离线，最后在线 " + fmtAgo(d.last_seen)];
    if (d.nat) tip.push("NAT " + natName(d.nat) + (d.ipv6 ? "，IPv6 可用" : ""));
    if (d.home_relay) tip.push("常驻中继 " + d.home_relay);
    const lx = side ? side * 29 : 0, ly = side ? -2 : top ? -48 : 43;
    const anchor = side ? (side > 0 ? "start" : "end") : "middle";
    nodes.append(s("g", { class: "topo-node", transform: `translate(${x} ${y})`, "text-anchor": anchor },
      s("title", null, tip.join("\n")),
      s("circle", { r: 19, class: d.online ? "n-on" : "n-off" }),
      d.online ? s("use", { class: "icon", href: "/assets/icons.svg#" + deviceIcon(d.os), x: -10, y: -10, width: 20, height: 20 }) : null,
      s("text", { x: lx, y: ly, class: "label" + (d.online ? "" : " off") }, shortName(d.name, side ? 10 : 13)),
      s("text", { x: lx, y: ly + 17, class: "sub" }, d.ip)));
  }
  svg.append(lines, labels, nodes);
}

// renderLinkList 在拓扑图旁列出每一对在线设备的连接情况。
function renderLinkList(list, devs, links) {
  const online = devs.filter((d) => d.online).length;
  if (!links.length) {
    list.replaceChildren(h("li", { class: "link-empty" }, online < 2
      ? "至少两台设备同时在线时，这里会显示连接状态。"
      : "设备尚未上报连接状态，稍后会自动刷新。"));
    return;
  }
  const items = links.map((l) => {
    const [state, ...stats] = linkText(l).split("，");
    return h("li", { class: l.idle ? "idle" : l.direct ? "direct" : "relay" },
      h("span", { class: "link-pair" }, h("span", null, l.a.name),
        h("span", { class: "link-sep", "aria-hidden": "true" }, "⇄"), h("span", null, l.b.name)),
      h("span", { class: "link-state" }, h("span", { class: "state" }, state),
        stats.map((stat) => h("span", { class: "num" }, stat))));
  });
  if (links.some((l) => !l.direct && !l.idle)) {
    items.push(h("li", { class: "link-hint" }, icon("relays"),
      "经中继也能正常连接，速度和延迟受中继服务器影响。可尝试在路由器上开启 UPnP，帮助设备直连。"));
  }
  list.replaceChildren(...items);
}
