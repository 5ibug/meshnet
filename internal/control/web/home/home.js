// MeshNet 首页：从 /api/releases 读取已发布的版本，生成下载区和更新日志；按访客的系统推荐安装包。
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

function fmtBytes(n) {
  if (!n) return "";
  const u = ["B", "KB", "MB", "GB"];
  let i = 0;
  while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
  return (i ? n.toFixed(1) : n) + " " + u[i];
}

function fmtDate(t) {
  const d = new Date(t);
  if (!t || d.getFullYear() < 2000) return "";
  return `${d.getFullYear()} 年 ${d.getMonth() + 1} 月 ${d.getDate()} 日`;
}

let toastTimer;
function toast(msg) {
  const t = $("#toast");
  t.textContent = msg;
  t.classList.add("show");
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => t.classList.remove("show"), 2200);
}

// 访客的平台：返回与服务端平台标识一致的候选列表（越靠前越匹配）
async function detectPlatform() {
  const ua = navigator.userAgent;
  let os = "";
  // iPadOS 的 Safari 默认伪装成 Mac：靠触摸点数区分
  if (/iPhone|iPad|iPod/.test(ua) || (/Macintosh/.test(ua) && navigator.maxTouchPoints > 1)) return ["ios"];
  if (/Android/.test(ua)) return ["android"];
  if (/Mac OS X|Macintosh/.test(ua)) os = "darwin";
  else if (/Windows/.test(ua)) os = "windows";
  else if (/Linux/.test(ua) && !/Android/.test(ua)) os = "linux";
  if (!os) return [];
  if (os === "darwin") return ["darwin-dmg", "darwin"]; // 优先拖拽安装镜像，旧版本只有 zip
  let arch = "amd64";
  try {
    if (navigator.userAgentData && navigator.userAgentData.getHighEntropyValues) {
      const v = await navigator.userAgentData.getHighEntropyValues(["architecture"]);
      if (v.architecture === "arm") arch = "arm64";
    } else if (/aarch64|arm64/i.test(ua)) {
      arch = "arm64";
    }
  } catch { /* 默认 x64 */ }
  // Windows 优先给安装程序，旧版本只有压缩包
  if (os === "windows") return [`${os}-${arch}-setup`, `${os}-${arch}`, `${os}-amd64-setup`, `${os}-amd64`];
  return [`${os}-${arch}`, `${os}-amd64`];
}

const SHORT = {
  "darwin-dmg": "macOS",
  "darwin": "macOS",
  "windows-amd64-setup": "Windows",
  "windows-arm64-setup": "Windows ARM",
  "windows-amd64": "Windows",
  "windows-arm64": "Windows ARM",
  "linux-amd64": "Linux",
  "linux-arm64": "Linux ARM",
  "fnos-x86": "飞牛 fnOS",
  "fnos-arm": "飞牛 fnOS ARM",
  "android": "Android",
  "ios": "iOS",
};

function notesOf(rel) {
  return (rel.notes || "").split("\n").map((l) => l.replace(/^\s*[-*•·]\s*/, "").trim()).filter(Boolean);
}

async function copy(text) {
  try {
    await navigator.clipboard.writeText(text);
    toast("已复制 SHA-256 校验值");
  } catch {
    toast(text);
  }
}

function renderDownloads(latest, mine) {
  $("#dl-empty").hidden = !!latest;
  if (!latest) return;
  const date = fmtDate(latest.published_at);
  $("#dl-version").textContent = `版本 ${latest.version}${date ? "，" + date + "发布" : ""}`;

  $("#dl-list").replaceChildren(...latest.files.map((f) => {
    const isMine = mine && f.platform === mine.platform;
    return h("div", { class: "dl-row" + (isMine ? " mine" : ""), role: "listitem" },
      h("div", { class: "dl-os" }, f.label, isMine ? h("small", null, "适合这台设备") : null),
      h("div", { class: "dl-file" }, f.name, h("small", null, fmtBytes(f.size) || "外部下载")),
      f.sha256
        ? h("button", { class: "dl-sum", title: "SHA-256：" + f.sha256 + "（点击复制）", onclick: () => copy(f.sha256) }, "SHA-256 " + f.sha256.slice(0, 16) + "…")
        : h("span", null),
      h("a", { class: "btn" + (isMine ? " btn-primary" : ""), href: f.url, rel: "noopener" }, "下载"));
  }));

  $("#dl-android").hidden = !latest.files.some((f) => f.platform === "android");
  $("#dl-ios").hidden = !latest.files.some((f) => f.platform === "ios");
  $("#dl-fnos").hidden = !latest.files.some((f) => f.platform.startsWith("fnos-"));

  const linux = mine?.platform.startsWith("linux") ? mine : latest.files.find((f) => f.platform === "linux-amd64") || latest.files.find((f) => f.platform.startsWith("linux"));
  $("#dl-cli").hidden = !linux;
  if (linux) {
    const dir = linux.name.replace(/\.tar\.gz$/, "");
    $("#cli-cmd").textContent =
      `curl -fL -o meshnet.tar.gz ${location.origin}/download/latest/${linux.platform}\n` +
      `tar xzf meshnet.tar.gz && sudo ./${dir}/meshnet install\n` +
      `sudo meshnet login --server ${location.origin}`;
  }
}

function renderHero(latest, mine) {
  if (!latest) return;
  $("#hero-version").hidden = false;
  $("#hero-version").textContent = "最新版本 " + latest.version;
  const platforms = latest.files.map((f) => (SHORT[f.platform] || f.label).replace(/ ARM$/, ""));
  const size = mine?.size ? fmtBytes(mine.size) + "  ·  " : "";
  $("#hero-note").textContent = size + [...new Set(platforms)].join("  /  ") + "  ·  全部下载";
  if (mine) {
    $("#hero-dl span").textContent = `下载 ${SHORT[mine.platform] || mine.label} 版`;
    $("#hero-dl").href = mine.url;
    $("#hero-dl").rel = "noopener";
  }
}

function renderLog(rels) {
  const log = $("#log");
  if (!rels.length) {
    log.replaceChildren(h("p", { class: "empty" }, "还没有发布过版本。"));
    return;
  }
  log.replaceChildren(...rels.slice(0, 8).map((r) => {
    const notes = notesOf(r);
    return h("article", null,
      h("div", null,
        h("h3", null, r.version),
        h("time", { datetime: r.published_at }, fmtDate(r.published_at)),
        r.force ? h("span", { class: "force" }, "重要更新") : null),
      notes.length ? h("ul", null, notes.map((n) => h("li", null, n))) : h("p", { class: "empty" }, "没有更新说明。"));
  }));
}

(async () => {
  // 账号入口：开放注册时显示“注册账号”
  fetch("/user/api/config").then((r) => r.json()).then((c) => {
    if (c.allow_signup) {
      $("#hero-signup").href = "/user/#register";
      $("#hero-signup span").textContent = "注册账号";
    }
  }).catch(() => { /* 保留快速开始入口 */ });

  let rels = [];
  try {
    const res = await fetch("/api/releases");
    if (!res.ok) throw new Error();
    const r = await res.json();
    rels = r.releases || [];
  } catch {
    $("#dl-empty").hidden = false;
    $("#dl-empty").textContent = "无法加载安装包，请稍后刷新页面。";
    $("#log").textContent = "无法加载更新日志。";
    return;
  }
  const latest = rels[0];
  let mine = null;
  if (latest) {
    for (const p of await detectPlatform()) {
      mine = latest.files.find((f) => f.platform === p);
      if (mine) break;
    }
  }
  renderHero(latest, mine);
  renderDownloads(latest, mine);
  renderLog(rels);
})();
