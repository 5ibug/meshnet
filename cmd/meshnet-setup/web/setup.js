// MeshNet 安装程序界面（原生 JS）。所有文字通过 textContent 写入。
"use strict";

const $ = (s) => document.querySelector(s);

async function api(method, path, body) {
  const opts = { method };
  if (body !== undefined) {
    opts.headers = { "Content-Type": "application/json" };
    opts.body = JSON.stringify(body);
  }
  const res = await fetch("/api" + path, opts);
  if (res.status === 204) return null;
  const data = await res.json().catch(() => null);
  if (!res.ok) throw new Error((data && data.error) || `请求失败（${res.status}）`);
  return data;
}

function li(text, sub) {
  const el = document.createElement("li");
  el.append(text);
  if (sub) {
    const s = document.createElement("small");
    s.textContent = sub;
    el.append(s);
  }
  return el;
}

// 和 Go 的 update.Compare 一致：a 较新返回正数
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

const STEPS = {
  install: [
    ["close", "关闭正在运行的 MeshNet"],
    ["files", "复制程序文件"],
    ["shortcuts", "创建快捷方式"],
    ["service", "安装后台服务"],
  ],
  uninstall: [
    ["close", "关闭正在运行的 MeshNet"],
    ["service", "移除后台服务"],
    ["files", "删除程序文件和快捷方式"],
  ],
};

let info = null;
let page = "";
let timer = null;

function show(p) {
  page = p;
  for (const id of ["welcome", "progress", "done"]) $("#page-" + id).hidden = id !== p;
}

function renderWelcome() {
  show("welcome");
  const v = info.version, old = info.installed;
  const go = $("#go");
  $("#w-plan").replaceChildren();
  $("#w-warn").hidden = true;
  if (info.mode === "uninstall") {
    $("#bar-sub").textContent = "卸载";
    $("#w-title").textContent = old ? `卸载 MeshNet ${old}` : "卸载 MeshNet";
    $("#w-lead").textContent = "将从这台电脑移除：";
    $("#w-plan").append(
      li("后台服务和虚拟网卡", "卸载后这台电脑会离开 MeshNet 网络"),
      li("桌面和开始菜单里的快捷方式"),
      li("程序文件", info.dir));
    $("#w-warn").hidden = false;
    $("#w-warn").className = "note";
    $("#w-warn").textContent = "本机的登录状态会保留，以后重新安装可以直接使用。";
    $("#w-desktop-wrap").hidden = true;
    go.textContent = "卸载";
    go.classList.add("danger");
  } else {
    $("#bar-sub").textContent = "安装程序";
    let title = `安装 MeshNet ${v}`;
    let lead = "MeshNet 把你的设备连成一个虚拟局域网。安装程序会：";
    let label = "安装";
    if (old && old === v) {
      title = `重新安装 MeshNet ${v}`;
      label = "重新安装";
    } else if (old && cmpVer(old, v) > 0) {
      title = `安装 MeshNet ${v}`;
      $("#w-warn").hidden = false;
      $("#w-warn").className = "note warn";
      $("#w-warn").textContent = `这台电脑已经安装了更新的 ${old}，继续会换成较旧的 ${v}。`;
    } else if (old) {
      title = `把 MeshNet 从 ${old} 更新到 ${v}`;
      lead = "更新会：";
      label = "更新";
    }
    $("#w-title").textContent = title;
    $("#w-lead").textContent = lead;
    $("#w-plan").append(
      li(old ? "关闭正在运行的 MeshNet 窗口，替换为新版本" : "把程序安装到", info.dir),
      li("在开始菜单添加 MeshNet"),
      li(old ? "更新后台服务" : "安装后台服务，用来创建虚拟网卡", "会弹出“用户帐户控制”窗口，请点“是”" + (old ? "；网络会中断几秒" : "")));
    $("#w-desktop-wrap").hidden = false;
    go.textContent = label;
    go.classList.remove("danger");
  }
  go.disabled = false;
  $("#cancel").hidden = false;
  $("#cancel").disabled = false;
  go.focus();
}

function renderProgress(st) {
  if (page !== "progress") {
    show("progress");
    $("#p-title").textContent = info.mode === "uninstall" ? "正在卸载…" : "正在安装…";
    $("#p-steps").replaceChildren(...STEPS[info.mode].map(([id, text]) => {
      const el = li(text);
      el.dataset.step = id;
      return el;
    }));
    $("#go").disabled = true;
    $("#go").textContent = "请稍候…";
    $("#cancel").hidden = true;
  }
  const ids = STEPS[info.mode].map((s) => s[0]);
  const cur = st.done ? ids.length : Math.max(0, ids.indexOf(st.step));
  for (const el of $("#p-steps").children) {
    const i = ids.indexOf(el.dataset.step);
    el.className = i < cur ? "ok" : i === cur ? (st.error && st.done ? "fail" : "active") : "";
  }
  const svc = !st.done && st.step === "service";
  $("#p-hint").hidden = !svc;
  $("#p-hint").textContent = info.mode === "uninstall"
    ? "请在弹出的“用户帐户控制”窗口中点“是”，以便移除后台服务。"
    : "请在弹出的“用户帐户控制”窗口中点“是”。后台服务以管理员权限运行，负责创建虚拟网卡。";
}

function renderDone(st) {
  show("done");
  const un = info.mode === "uninstall";
  const failed = !!st.error;
  $("#d-title").textContent = failed ? (un ? "卸载没有完成" : "安装没有完成") : (un ? "MeshNet 已卸载" : "安装完成");
  $("#d-lead").textContent = failed
    ? st.error
    : un ? "感谢使用 MeshNet。" : `MeshNet ${info.version} 已安装。以后可以从桌面或开始菜单打开它。`;
  const warns = st.warnings || [];
  $("#d-warn").hidden = warns.length === 0;
  $("#d-warn").replaceChildren(...warns.map((w) => { const p = document.createElement("p"); p.textContent = w; return p; }));
  const olds = st.old_dirs || [];
  $("#d-old").hidden = olds.length === 0;
  $("#d-old-list").replaceChildren(...olds.map((d) => li(d)));
  $("#d-launch-wrap").hidden = un || failed;
  $("#cancel").hidden = true;
  const go = $("#go");
  go.classList.remove("danger");
  go.textContent = failed ? "关闭" : "完成";
  go.disabled = false;
  go.focus();
}

async function poll() {
  try {
    const st = await api("GET", "/state");
    if (st.done) {
      clearInterval(timer);
      renderProgress(st);
      setTimeout(() => renderDone(st), 400);
    } else if (st.running) {
      renderProgress(st);
    }
  } catch { /* 下次再试 */ }
}

$("#go").addEventListener("click", async () => {
  $("#foot-msg").textContent = "";
  try {
    if (page === "welcome") {
      $("#go").disabled = true;
      await api("POST", "/run", { desktop: $("#w-desktop").checked });
      renderProgress({ step: "close" });
      timer = setInterval(poll, 300);
    } else if (page === "done") {
      await api("POST", "/finish", { launch: !$("#d-launch-wrap").hidden && $("#d-launch").checked });
    }
  } catch (e) {
    $("#go").disabled = false;
    $("#foot-msg").textContent = e.message;
  }
});

$("#cancel").addEventListener("click", () => api("POST", "/cancel").catch((e) => { $("#foot-msg").textContent = e.message; }));
document.addEventListener("keydown", (e) => {
  if (e.key === "Escape" && page === "welcome") $("#cancel").click();
});

(async () => {
  try {
    info = await api("GET", "/info");
  } catch (e) {
    $("#foot-msg").textContent = e.message;
    return;
  }
  const st = await api("GET", "/state").catch(() => null);
  if (st && (st.running || st.done)) {
    renderProgress(st);
    if (st.done) renderDone(st);
    else timer = setInterval(poll, 300);
  } else {
    renderWelcome();
  }
})();
