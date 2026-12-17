// MeshNet 管理后台（原生 JS，无构建步骤）
// 安全约定：所有来自服务器的数据（设备名、账号名等）一律通过 textContent 写入页面，不使用 innerHTML。
"use strict";
// ---------- 接口 ----------

class AuthError extends Error {}

async function api(method, path, body) {
  const opts = {
    method,
    credentials: "same-origin",
    headers: { "X-MeshNet-Admin": "1" },
  };
  if (body !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const res = await fetch("/admin/api" + path, opts);
  if (res.status === 401 && path !== "/login") {
    showLogin();
    throw new AuthError("请先登录");
  }
  if (res.status === 204) return null;
  let data = null;
  try { data = await res.json(); } catch { /* 无内容 */ }
  if (!res.ok) throw new Error((data && data.error) || `请求失败（${res.status}）`);
  return data;
}

// 执行一个修改操作：成功显示提示并刷新当前页，失败显示错误。
async function act(fn, okMsg) {
  try {
    await fn();
    if (okMsg) toast(okMsg);
    await refresh();
  } catch (e) {
    if (!(e instanceof AuthError)) toast(e.message, true);
  }
}

// ---------- 登录 ----------

let me = null;
let topoUser = null;    // 概览里正在查看拓扑的账号
let lastTopology = [];

function showLogin() {
  me = null;
  topoUser = null;
  resetDevices();
  stopPolling();
  $("#app-view").hidden = true;
  $("#login-view").hidden = false;
  $("#login-form").password.value = "";
}

async function showApp(user) {
  me = user;
  $("#me").textContent = user;
  $("#login-view").hidden = true;
  $("#app-view").hidden = false;
  await route();
}

$("#login-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const f = e.target;
  const btn = f.querySelector("button");
  $("#login-error").textContent = "";
  btn.disabled = true;
  try {
    const r = await api("POST", "/login", { user: f.user.value, password: f.password.value });
    await showApp(r.user);
  } catch (err) {
    $("#login-error").textContent = err.message;
  } finally {
    btn.disabled = false;
  }
});

$("#logout").addEventListener("click", async () => {
  try { await api("POST", "/logout"); } catch { /* 忽略 */ }
  showLogin();
});

// ---------- 路由与刷新 ----------

const PAGES = ["overview", "devices", "users", "relays", "messages", "releases", "settings"];
let current = "overview";
let pollTimer = null;

function stopPolling() {
  clearInterval(pollTimer);
  pollTimer = null;
}

async function route() {
  const name = location.hash.slice(1);
  current = PAGES.includes(name) ? name : "overview";
  for (const p of PAGES) {
    $("#page-" + p).hidden = p !== current;
    const tab = document.querySelector(`.tabs a[data-tab="${p}"]`);
    if (p === current) tab.setAttribute("aria-current", "page");
    else tab.removeAttribute("aria-current");
  }
  stopPolling();
  // 概览和设备页每 10 秒自动刷新
  if (current === "overview" || current === "devices" || current === "relays") {
    pollTimer = setInterval(() => { if (!document.hidden) refresh(); }, 10000);
  }
  await refresh();
}

window.addEventListener("hashchange", () => { if (me) route(); });

async function refresh() {
  try {
    if (current === "overview") renderOverview(await api("GET", "/overview"));
    else if (current === "devices") renderDeviceList(await api("GET", "/devices"));
    else if (current === "users") renderUsers(await api("GET", "/users"));
    else if (current === "relays") renderRelays(await api("GET", "/relays"));
    else if (current === "messages") renderMessages(await api("GET", "/messages"));
    else if (current === "releases") renderReleases(await api("GET", "/releases"));
    else if (current === "settings") renderSettings(await api("GET", "/settings"));
  } catch (e) {
    if (!(e instanceof AuthError)) toast(e.message, true);
  }
}

// ---------- 概览 ----------

$("#refresh-overview").addEventListener("click", async (e) => {
  const button = e.currentTarget;
  button.disabled = true;
  try { await refresh(); } finally { button.disabled = false; }
});

function renderOverview(o) {
  const metric = (name, label, value, unit = "") => h("div", { class: "panel metric" },
    h("div", null, icon(name), label), h("strong", null, value, h("small", null, unit)));
  $("#metrics").replaceChildren(
    metric("devices", "在线设备", o.online, " / " + o.devices + " 台"),
    metric("link", "直连设备对", o.direct_links),
    metric("relays", "中继设备对", o.relay_links),
    metric("network", "中继转发流量", fmtBytes(o.relay_bytes)),
  );
  const row = (k, v) => [h("dt", null, k), h("dd", null, v)];
  $("#facts").replaceChildren(
    ...row("账号总数", h("a", { href: "#users" }, o.users)),
    ...row("管理员", o.admins),
    ...row("离线设备", o.devices - o.online),
    ...row("机器数（按设备标识去重）", o.machines ?? "—"),
    ...row("开放注册", h("a", { href: "#settings" }, o.allow_signup ? "已开启" : "已关闭")),
  );

  const events = $("#events");
  if (!o.events.length) {
    events.replaceChildren(h("li", null, h("span", { class: "empty-line" }, "暂无动态")));
  } else {
    events.replaceChildren(...o.events.map((e) =>
      h("li", null,
        h("time", { datetime: e.time }, fmtTime(e.time)),
        h("span", null, e.text, e.user ? h("span", { class: "cell-sub" }, "账号 " + e.user) : null))));
  }

  renderQuality(o.topology);
}

// ---------- 连接质量（按账号） ----------
// 不同账号的设备互不相通，所以按账号统计；点账号名查看该账号的拓扑图。


function renderQuality(devs) {
  lastTopology = devs;
  const groups = new Map();
  for (const d of devs) {
    if (!groups.has(d.user)) groups.set(d.user, []);
    groups.get(d.user).push(d);
  }
  const rows = [...groups].map(([user, list]) => {
    const links = linkPairs(list);
    const direct = links.filter((l) => l.direct).length;
    return {
      user, list, links, direct, relayed: links.length - direct,
      online: list.filter((d) => d.online).length,
      bytes: list.reduce((n, d) => n + d.relay_sent, 0),
    };
  });
  // 有经中继连接的账号排在前面，方便排查
  rows.sort((a, b) => (b.relayed - a.relayed) || (b.bytes - a.bytes) || a.user.localeCompare(b.user));

  $("#quality-empty").hidden = rows.length > 0;
  $("#quality-table").hidden = rows.length === 0;
  replaceRows($("#quality-rows"), rows.map((r) => {
    const total = r.direct + r.relayed;
    const rate = h("span", { class: "direct-rate" },
      total ? h("progress", { max: total, value: r.direct, "aria-hidden": "true" }) : null,
      total ? Math.round((r.direct / total) * 100) + "%" : "—");
    return h("tr", { class: r.user === topoUser ? "selected" : null },
      h("td", null, h("button", {
        class: "btn-text account-toggle", "aria-pressed": r.user === topoUser ? "true" : "false",
        onclick: () => showAccountTopology(r.user === topoUser ? null : r.user),
      }, h("span", null, r.user))),
      h("td", { class: "num" }, r.online, h("span", { class: "device-total" }, " / " + r.list.length)),
      h("td", { class: "num" }, r.direct),
      h("td", { class: "num" + (r.relayed ? " warn" : "") }, h("span", null, r.relayed)),
      h("td", { class: "num" }, rate),
      h("td", { class: "num" }, fmtBytes(r.bytes)));
  }));

  if (topoUser && !groups.has(topoUser)) topoUser = null;
  drawAccountTopology();
}

function showAccountTopology(user) {
  topoUser = user;
  renderQuality(lastTopology);
  if (user) $("#acct-topo").scrollIntoView({ behavior: "smooth", block: "nearest" });
}

function drawAccountTopology() {
  const panel = $("#acct-topo");
  panel.hidden = !topoUser;
  if (!topoUser) return;
  const devs = lastTopology.filter((d) => d.user === topoUser);
  const links = linkPairs(devs);
  $("#acct-topo-title").textContent = `${topoUser} 的网络拓扑`;
  drawTopology($("#topo"), devs, links);
  renderLinkList($("#link-list"), devs, links);
}

$("#close-topo").addEventListener("click", () => showAccountTopology(null));

// ---------- 设备 ----------

function deviceRow(d) {
  return h("tr", null,
    deviceIdentity(d, true),
    h("td", null, d.user),
    h("td", { class: "ip" }, address(d.ip, "虚拟 IP")),
    h("td", null, h("span", { class: "state" + (d.online ? "" : " off") }, d.online ? "在线" : "离线")),
    h("td", null, connectionInfo(d)),
    h("td", { class: "num" }, fmtBytes(d.relay_sent + d.relay_received)),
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
    text: "设备会立即断开并从网络中移除。之后要重新加入，需要在该设备上重新登录。",
    ok: "移除设备", danger: true,
  });
  if (ok) act(() => api("DELETE", "/devices/" + encodeURIComponent(d.id)), `已移除设备 ${d.name}`);
}

// ---------- 中继节点 ----------

function relayState(r) {
  if (r.builtin) return h("span", { class: "state" }, "在线");
  if (!r.joined) return h("span", { class: "state off" }, "等待加入");
  if (!r.online) return h("span", { class: "state off" }, r.last_seen ? "失去联系" : "离线");
  if (!r.enabled) return h("span", { class: "state off" }, "已停用");
  return h("span", { class: "state" }, "在线");
}

function relayPorts(r) {
  if (r.builtin) return h("span", { class: "cell-sub" }, "随主服务器");
  const stun = !r.stun_port ? "无 STUN"
    : r.stun_error ? h("span", { class: "cell-warn", title: r.stun_error }, `UDP ${r.stun_port} 监听失败`)
    : r.online && !r.stun_listening ? `UDP ${r.stun_port}（等待生效）`
    : `UDP ${r.stun_port}`;
  return h("div", null, `TCP ${r.port}`, typeof stun === "string" ? h("span", { class: "cell-sub" }, stun) : stun);
}

function relayCert(r) {
  if (r.builtin) return h("span", { class: "cell-sub" }, "随主服务器");
  const c = r.tls;
  if (!c) return h("span", { class: "cell-sub" }, r.url.startsWith("http://") ? "明文（仅测试）" : "—");
  const days = Math.floor((new Date(c.not_after) - Date.now()) / 86400000);
  const kind = c.mode === "file" ? "证书文件" : "自签，自动续签";
  const until = `有效至 ${fmtDate(c.not_after)}`;
  // 自签证书剩 30 天时自动续签；证书文件需要管理员自己更新
  const warn = days < 0 ? "已过期" : c.mode === "file" && days < 15 ? `${days} 天后过期` : null;
  return h("div", { title: `公钥指纹（客户端按它校验）：\n${c.pin}\n证书名称：${(c.names || []).join(", ")}` },
    kind,
    h("span", { class: "cell-sub" }, until),
    warn ? h("span", { class: "cell-warn" }, warn) : null,
    h("span", { class: "cell-sub pin" }, c.pin.slice(0, 7 + 12) + "…"));
}

function renderRelays(d) {
  $("#relay-bin-missing").hidden = d.bin_ok;
  $("#relay-bin-path").textContent = d.bin_dir + "/meshrelay-linux-amd64";
  replaceRows($("#relay-rows"), d.relays.map((r) => {
    const sub = r.builtin ? ["内置于控制服务器，所有设备始终连接"]
      : [[r.code, r.url].join("  ·  "), [r.version && "v" + r.version, r.arch, r.addr, r.hostname].filter(Boolean).join("  ·  ")].filter(Boolean);
    const lat = Object.entries(r.latency || {}).sort((a, b) => a[1] - b[1]);
    const latTitle = lat.length ? "各设备到此节点的延迟：\n" + lat.map(([n, ms]) => `${n}  ${Math.round(ms)} ms`).join("\n") : null;
    const actions = r.builtin ? [] : [
      h("button", { class: "btn-text", onclick: () => editRelay(r) }, "编辑"),
      h("button", { class: "btn-text", onclick: () => relayJoin(r) }, r.joined ? "重新加入" : "加入命令"),
      h("button", { class: "btn-text", onclick: () => setRelayEnabled(r, !r.enabled) }, r.enabled ? "停用" : "启用"),
      h("button", { class: "btn-text danger", onclick: () => deleteRelay(r) }, "删除"),
    ];
    const notes = [];
    if (!r.builtin && r.join_expires) notes.push(h("span", { class: "cell-sub" }, "加入命令 " + fmtTime(r.join_expires) + " 前有效"));
    if (!r.builtin && r.last_seen && !r.online) notes.push(h("span", { class: "cell-sub" }, "最后心跳 " + fmtAgo(r.last_seen)));
    if (r.update_to) notes.push(h("span", { class: "cell-sub" }, `正在自动升级到 ${r.update_to}`));
    if (r.update_error) notes.push(h("span", { class: "cell-warn", title: r.update_error }, "升级失败：" + r.update_error));
    return h("tr", null,
      h("td", null, r.name, r.owner ? h("span", { class: "owner-tag", title: "用户自建的节点，只给该账号的设备使用" }, "用户 " + r.owner) : null,
        sub.map((line) => h("span", { class: "cell-sub" }, line))),
      h("td", null, relayState(r), notes),
      h("td", null, relayPorts(r)),
      h("td", null, relayCert(r)),
      h("td", { title: latTitle }, r.online ? `${r.clients} 个连接` : "—",
        h("span", { class: "cell-sub" }, `${r.home_devices} 台设备常驻 · 已转发 ${fmtBytes(r.bytes)}`)),
      h("td", { class: "actions" }, actions));
  }));
}

function showJoin(info, title) {
  $("#join-title").textContent = title;
  $("#join-cmd").textContent = info.command;
  const r = info.relay;
  $("#join-ports").textContent = `TCP ${r.port}` + (r.stun_port ? ` 和 UDP ${r.stun_port}` : "");
  $("#join-expires").textContent = `命令只能使用一次，${fmtTime(info.expires)} 前有效。重新安装或换服务器时点"重新加入"生成新命令。`;
  $("#join-box").hidden = false;
  $("#join-box").scrollIntoView({ block: "nearest" });
}

$("#join-copy").addEventListener("click", async () => {
  try {
    await navigator.clipboard.writeText($("#join-cmd").textContent);
    toast("已复制加入命令");
  } catch {
    toast("复制失败，请手动选择命令复制", true);
  }
});

$("#create-relay").addEventListener("submit", (e) => {
  e.preventDefault();
  const f = e.target;
  act(async () => {
    const info = await api("POST", "/relays", { code: f.code.value, name: f.name.value, url: f.url.value, stun_port: Number(f.stun_port.value) });
    f.reset();
    showJoin(info, `节点 ${info.relay.name} 已添加，在节点服务器上运行加入命令`);
  });
});

async function relayJoin(r) {
  if (r.joined) {
    const ok = await ask({
      title: `为 ${r.name} 生成新的加入命令？`,
      text: "用于重装节点或换到另一台服务器。新命令使用后，原来的凭据作废。",
      ok: "生成命令",
    });
    if (!ok) return;
  }
  act(async () => {
    const info = await api("POST", `/relays/${r.id}/join`);
    showJoin(info, `${r.name} 的加入命令`);
  });
}

let editingRelay = null;

function editRelay(r) {
  editingRelay = r;
  const dlg = $("#relay-dialog");
  const f = $("#relay-form");
  $("#relay-dialog-title").textContent = `编辑 ${r.name}`;
  $("#relay-dialog-error").textContent = "";
  f.name.value = r.name;
  f.url.value = r.url;
  f.stun_port.value = r.stun_port;
  dlg.returnValue = "";
  dlg.showModal();
  f.name.focus();
}

$("#relay-cancel").addEventListener("click", () => $("#relay-dialog").close());

$("#relay-form").addEventListener("submit", async (e) => {
  const dlg = $("#relay-dialog");
  e.preventDefault(); // 保存成功后才关闭
  const f = e.target;
  try {
    await api("PATCH", `/relays/${editingRelay.id}`, { name: f.name.value, url: f.url.value, stun_port: Number(f.stun_port.value) });
    dlg.close("ok");
    toast("已保存");
    refresh();
  } catch (err) {
    if (!(err instanceof AuthError)) $("#relay-dialog-error").textContent = err.message;
  }
});

async function setRelayEnabled(r, enabled) {
  if (!enabled) {
    const ok = await ask({
      title: `停用 ${r.name}？`,
      text: "停用后不再分配给客户端，以它为常驻中继的设备会在几秒内改用其他节点。节点程序继续运行，可以随时重新启用。",
      ok: "停用", danger: true,
    });
    if (!ok) return;
  }
  act(() => api("PATCH", `/relays/${r.id}`, { enabled }), enabled ? `已启用 ${r.name}` : `已停用 ${r.name}`);
}

async function deleteRelay(r) {
  const ok = await ask({
    title: `删除节点 ${r.name}？`,
    text: "节点凭据立即作废，客户端不再使用它。要再次使用需要重新添加并安装。可以在节点服务器上运行 systemctl disable --now meshrelay 停止程序。",
    ok: "删除节点", danger: true,
  });
  if (ok) act(() => api("DELETE", `/relays/${r.id}`), `已删除 ${r.name}`);
}

// ---------- 公告 ----------

const KIND_NAMES = { popup: "强制公告", notice: "普通消息" };

function renderMessages(d) {
  const msgs = d.messages || [];
  $("#message-sub").textContent = `共 ${d.machines} 台机器（按设备标识去重）`;
  $("#messages-empty").hidden = msgs.length > 0;
  $("#message-list").replaceChildren(...msgs.map((m) => {
    const pct = d.machines ? Math.min(100, Math.round(m.reads * 100 / d.machines)) : 0;
    return h("article", { class: "panel message-card" + (m.kind === "popup" ? " popup" : "") },
      h("header", null,
        h("span", { class: "kind-tag" }, KIND_NAMES[m.kind] || m.kind),
        h("h3", null, m.title),
        h("div", { class: "message-actions" },
          h("button", { class: "btn-text", onclick: () => editMessage(m) }, "编辑"),
          h("button", { class: "btn-text danger", onclick: () => deleteMessage(m) }, "删除"))),
      m.body ? h("p", { class: "message-body" }, m.body) : null,
      h("footer", null,
        h("span", null, `${m.author} 发布于 ${fmtTime(m.created)}`),
        h("span", { class: "read-meter", title: "已读的机器数 / 机器总数" },
          h("progress", { class: "read-bar", max: 100, value: pct }),
          `${m.reads} / ${d.machines} 台已读`)));
  }));
}

$("#create-message").addEventListener("submit", (e) => {
  e.preventDefault();
  const f = e.target;
  const kind = f.kind.value;
  act(async () => {
    await api("POST", "/messages", { kind, title: f.title.value, body: f.body.value });
    f.reset();
  }, kind === "popup" ? "强制公告已发布" : "消息已发布");
});

let editingMessage = null;

function editMessage(m) {
  editingMessage = m;
  const f = $("#message-edit-form");
  f.kind.value = m.kind;
  f.title.value = m.title;
  f.body.value = m.body;
  $("#message-dialog-error").textContent = "";
  $("#message-dialog").showModal();
  f.title.focus();
}

$("#message-cancel").addEventListener("click", () => $("#message-dialog").close());

$("#message-edit-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const f = e.target;
  try {
    await api("PATCH", `/messages/${editingMessage.id}`, { kind: f.kind.value, title: f.title.value, body: f.body.value });
    $("#message-dialog").close("ok");
    toast("已保存");
    refresh();
  } catch (err) {
    if (!(err instanceof AuthError)) $("#message-dialog-error").textContent = err.message;
  }
});

async function deleteMessage(m) {
  const ok = await ask({
    title: `删除公告“${m.title}”？`,
    text: "客户端的消息中心里也会随之消失，已读记录一并删除。",
    ok: "删除", danger: true,
  });
  if (ok) act(() => api("DELETE", `/messages/${m.id}`), "已删除");
}

// ---------- 账号 ----------

function renderUsers(users) {
  replaceRows($("#user-rows"), users.map((u) => {
    const self = u.name === me;
    const actions = [h("button", { class: "btn-text", onclick: () => resetPassword(u) }, "重置密码")];
    if (!self) {
      actions.push(
        h("button", { class: "btn-text", onclick: () => setAdmin(u, !u.admin) }, u.admin ? "取消管理员" : "设为管理员"),
        h("button", { class: "btn-text", onclick: () => setDisabled(u, !u.disabled) }, u.disabled ? "启用" : "停用"),
        h("button", { class: "btn-text danger", onclick: () => deleteUser(u) }, "删除"));
    }
    return h("tr", null,
      h("td", null, u.name, self ? h("span", { class: "cell-sub" }, "当前登录") : null),
      h("td", null, u.admin ? h("span", { class: "tag" }, "管理员") : "成员"),
      h("td", null, u.disabled ? h("span", { class: "tag danger" }, "已停用") : "正常"),
      h("td", { class: "num" }, `${u.online_devices} 台在线 / 共 ${u.devices} 台`),
      h("td", null, fmtDate(u.created)),
      h("td", { class: "actions" }, actions));
  }));
}

$("#create-user").addEventListener("submit", (e) => {
  e.preventDefault();
  const f = e.target;
  const body = { name: f.name.value.trim(), password: f.password.value, admin: f.admin.checked };
  act(async () => {
    await api("POST", "/users", body);
    f.reset();
  }, `已创建账号 ${body.name}`);
});

async function resetPassword(u) {
  const pw = await ask({
    title: `重置 ${u.name} 的密码`,
    text: "已登录的设备不受影响；之后在新设备上登录需要使用新密码。",
    ok: "重置密码",
    input: { label: "新密码", type: "password", minlength: 6 },
  });
  if (pw != null) act(() => api("PATCH", "/users/" + encodeURIComponent(u.name), { password: pw }), `已重置 ${u.name} 的密码`);
}

async function setAdmin(u, admin) {
  const ok = await ask({
    title: admin ? `将 ${u.name} 设为管理员？` : `取消 ${u.name} 的管理员身份？`,
    text: admin ? "管理员可以登录管理后台，管理所有账号和设备。" : "该账号将无法再登录管理后台。",
    ok: admin ? "设为管理员" : "取消管理员",
  });
  if (ok) act(() => api("PATCH", "/users/" + encodeURIComponent(u.name), { admin }), "已更新");
}

async function setDisabled(u, disabled) {
  const ok = await ask({
    title: disabled ? `停用账号 ${u.name}？` : `启用账号 ${u.name}？`,
    text: disabled ? "该账号的所有设备会立即断开，且无法再登录。设备上需要重新登录才能恢复。" : "启用后该账号可以重新登录。",
    ok: disabled ? "停用账号" : "启用账号",
    danger: disabled,
  });
  if (ok) act(() => api("PATCH", "/users/" + encodeURIComponent(u.name), { disabled }), disabled ? `已停用 ${u.name}` : `已启用 ${u.name}`);
}

async function deleteUser(u) {
  const ok = await ask({
    title: `删除账号 ${u.name}？`,
    text: `该账号及其 ${u.devices} 台设备会被永久删除，无法恢复。`,
    ok: "删除账号", danger: true,
  });
  if (ok) act(() => api("DELETE", "/users/" + encodeURIComponent(u.name)), `已删除账号 ${u.name}`);
}

// ---------- 版本发布 ----------

function renderReleases(r) {
  $("#release-latest").textContent = r.latest ? `当前对外最新版本 ${r.latest}` : "还没有发布任何版本";
  $("#releases-empty").hidden = r.releases.length > 0;
  $("#release-list").replaceChildren(...r.releases.map((rel) => releaseCard(rel, r)));
}

function releaseCard(rel, r) {
  const v = rel.version;
  const path = "/releases/" + encodeURIComponent(v);
  const uploaded = rel.files.filter((f) => f.file).length;

  const status = rel.published
    ? h("span", { class: "tag tag-live" }, v === r.latest ? "已发布 · 最新" : "已发布")
    : h("span", { class: "tag" }, "草稿");
  const when = rel.published ? `发布于 ${fmtDate(rel.published_at)}` : `创建于 ${fmtDate(rel.created)}`;

  const notes = h("textarea", { rows: 3, "aria-label": `版本 ${v} 的更新说明` });
  notes.value = rel.notes || "";
  const saveNotes = h("button", { class: "btn", type: "button", hidden: true,
    onclick: () => act(() => api("PATCH", path, { notes: notes.value }), "已保存更新说明") }, "保存说明");
  notes.addEventListener("input", () => { saveNotes.hidden = notes.value === (rel.notes || ""); });

  const force = h("input", { type: "checkbox" });
  force.checked = !!rel.force;
  force.addEventListener("change", () => act(() => api("PATCH", path, { force: force.checked }),
    force.checked ? "已标记为重要更新" : "已取消重要更新"));

  const publish = rel.published
    ? h("button", { class: "btn", onclick: () => unpublish(rel) }, "撤回")
    : h("button", { class: "btn btn-primary", disabled: uploaded === 0,
        title: uploaded === 0 ? "先上传至少一个安装包" : null, onclick: () => publishRelease(rel) }, "发布");

  return h("article", { class: "panel release" + (rel.published ? "" : " draft") },
    h("header", { class: "release-head" },
      h("h3", { class: "release-version" }, v),
      status,
      rel.force ? h("span", { class: "tag danger" }, "重要更新") : null,
      h("span", { class: "release-when" }, when),
      h("div", { class: "release-actions" },
        publish,
        h("button", { class: "btn-text danger", onclick: () => deleteRelease(rel) }, "删除版本"))),
    h("div", { class: "release-notes" },
      notes,
      h("div", { class: "release-notes-side" },
        h("label", { class: "check" }, force, "重要更新"),
        saveNotes)),
    h("table", { class: "release-files" },
      h("tbody", null, rel.files.map((f) => fileRow(rel, f)))));
}

function fileRow(rel, f) {
  const path = `/releases/${encodeURIComponent(rel.version)}/files/${f.platform}`;
  const cell = h("td", null);
  if (f.file) {
    const meta = f.file.external ? [fmtBytes(f.file.size), "外部地址"].filter(Boolean).join("  ·  ") : fmtBytes(f.file.size);
    cell.append(
      h("a", { href: f.url, class: "file-link", rel: "noopener" }, f.file.name),
      h("span", { class: "cell-sub" }, meta + (f.file.sha256 ? `  ·  SHA-256 ${f.file.sha256.slice(0, 12)}…` : "")));
    if (f.file.sha256) cell.lastChild.title = f.file.sha256;
  } else {
    cell.append(h("span", { class: "cell-sub" }, "未上传"));
  }
  return h("tr", null,
    h("th", { scope: "row" }, f.label),
    cell,
    h("td", { class: "actions" },
      h("button", { class: "btn-text", onclick: () => pickAndUpload(rel, f, cell) }, f.file ? "替换文件" : "上传文件"),
      h("button", { class: "btn-text", onclick: () => linkExternal(rel, f) }, "外部地址"),
      f.file ? h("button", { class: "btn-text danger", onclick: () => removeFile(rel, f) }, "删除") : null));
}

$("#create-release").addEventListener("submit", (e) => {
  e.preventDefault();
  const f = e.target;
  const body = { version: f.version.value.trim(), notes: f.notes.value, force: f.force.checked };
  act(async () => {
    await api("POST", "/releases", body);
    f.reset();
  }, `已创建版本 ${body.version.replace(/^v/, "")}（草稿）`);
});

function pickAndUpload(rel, f, cell) {
  const input = $("#release-file");
  input.value = "";
  input.onchange = () => {
    const file = input.files[0];
    if (file) upload(rel, f, file, cell);
  };
  input.click();
}

// 用 XMLHttpRequest 上传，以便显示进度
function upload(rel, f, file, cell) {
  const progress = h("span", { class: "upload-progress" }, `上传 ${file.name}  0%`);
  cell.replaceChildren(progress);
  const xhr = new XMLHttpRequest();
  xhr.open("PUT", `/admin/api/releases/${encodeURIComponent(rel.version)}/files/${f.platform}`);
  xhr.setRequestHeader("X-MeshNet-Admin", "1");
  xhr.setRequestHeader("Content-Type", "application/octet-stream");
  xhr.setRequestHeader("X-File-Name", encodeURIComponent(file.name));
  xhr.upload.onprogress = (e) => {
    if (e.lengthComputable) progress.textContent = `上传 ${file.name}  ${Math.floor((e.loaded / e.total) * 100)}%`;
  };
  xhr.onload = () => {
    let data = null;
    try { data = JSON.parse(xhr.responseText); } catch { /* 无内容 */ }
    if (xhr.status === 401) return showLogin();
    if (xhr.status >= 200 && xhr.status < 300) toast(`已上传 ${file.name}`);
    else toast((data && data.error) || `上传失败（${xhr.status}）`, true);
    refresh();
  };
  xhr.onerror = () => { toast("上传失败：网络错误", true); refresh(); };
  xhr.send(file);
}

async function linkExternal(rel, f) {
  const url = await ask({
    title: `${rel.version} · ${f.label}`,
    text: "安装包放在对象存储或其他网站时，填写它的下载地址。保存时服务器会先下载一遍，算出文件大小和校验值；之后首页和客户端直接从这个地址下载。",
    ok: "保存地址",
    input: { label: "下载地址", value: f.file && f.file.external ? f.file.external : "https://" },
  });
  if (url == null) return;
  toast("正在下载并校验，文件大时需要一会儿…");
  act(() => api("PUT", `/releases/${encodeURIComponent(rel.version)}/files/${f.platform}`, { url }), "已保存下载地址");
}

async function removeFile(rel, f) {
  const last = rel.published && rel.files.filter((x) => x.file).length === 1;
  const ok = await ask({
    title: `删除 ${rel.version} 的 ${f.label} 安装包？`,
    text: last ? "这是该版本唯一的安装包，删除后版本会自动撤回。" : "首页将不再提供这个平台的下载。",
    ok: "删除安装包", danger: true,
  });
  if (ok) act(() => api("DELETE", `/releases/${encodeURIComponent(rel.version)}/files/${f.platform}`), "已删除安装包");
}

async function publishRelease(rel) {
  const missing = rel.files.filter((f) => !f.file).map((f) => f.label);
  const ok = await ask({
    title: `发布版本 ${rel.version}？`,
    text: (missing.length ? `以下平台还没有安装包，这些平台的用户只会看到下载页：${missing.join("、")}。\n\n` : "") +
      "发布后首页立即显示新版本，旧版本客户端会收到更新提示" + (rel.force ? "（重要更新，不能跳过）。" : "。"),
    ok: "发布",
  });
  if (ok) act(() => api("PATCH", "/releases/" + encodeURIComponent(rel.version), { published: true }), `已发布 ${rel.version}`);
}

async function unpublish(rel) {
  const ok = await ask({
    title: `撤回版本 ${rel.version}？`,
    text: "首页不再显示这个版本，客户端也不再收到它的更新提示。安装包会保留，可以重新发布。",
    ok: "撤回",
  });
  if (ok) act(() => api("PATCH", "/releases/" + encodeURIComponent(rel.version), { published: false }), `已撤回 ${rel.version}`);
}

async function deleteRelease(rel) {
  const ok = await ask({
    title: `删除版本 ${rel.version}？`,
    text: "版本记录和服务器上的安装包会被永久删除。",
    ok: "删除版本", danger: true,
  });
  if (ok) act(() => api("DELETE", "/releases/" + encodeURIComponent(rel.version)), `已删除版本 ${rel.version}`);
}

// ---------- 设置 ----------

function renderSettings(st) {
  $("#allow-signup").checked = !!st.allow_signup;
}

$("#allow-signup").addEventListener("change", (e) => {
  const on = e.target.checked;
  act(() => api("PUT", "/settings", { allow_signup: on }), on ? "已开启开放注册" : "已关闭开放注册");
});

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
    const r = await api("GET", "/me");
    await showApp(r.user);
  } catch {
    showLogin();
  }
})();
