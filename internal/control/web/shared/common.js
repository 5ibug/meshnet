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

const OS_NAMES = { darwin: "macOS", windows: "Windows", linux: "Linux" };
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
