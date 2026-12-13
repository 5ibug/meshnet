#!/usr/bin/env bash
# MeshNet 中继节点一键安装（Linux + systemd），由控制服务器提供。
#
# 在管理后台"中继"页添加节点后，复制加入命令到节点服务器上以 root 执行：
#
#   curl -fsSL __MESHNET_SERVER__/relay/install.sh | sudo bash -s -- --join <加入令牌>
#
# 节点的端口、名称等都在管理后台设置；程序有新版本时自动升级，不需要再登录节点服务器。
# 节点使用自签证书（自动续签），客户端按主服务器下发的指纹校验，不需要开放 80 / 443。
# 需要放行：节点地址中的 TCP 端口，以及 STUN 的 UDP 端口（默认 3478）。
set -euo pipefail

SERVER="__MESHNET_SERVER__"
JOIN=""
CONFIG=/etc/meshrelay/config.json
LIBDIR=/usr/local/lib/meshrelay
while [[ $# -gt 0 ]]; do
  case "$1" in
    --join) JOIN="${2:-}"; shift 2 ;;
    --server) SERVER="${2:-}"; shift 2 ;;
    *) echo "未知参数: $1" >&2; exit 1 ;;
  esac
done

if [[ $EUID -ne 0 ]]; then
  echo "请用 root 运行（curl ... | sudo bash -s -- --join <令牌>）" >&2
  exit 1
fi
[[ "$(uname -s)" == Linux ]] || { echo "只支持 Linux" >&2; exit 1; }
command -v systemctl >/dev/null || { echo "需要 systemd" >&2; exit 1; }
command -v curl >/dev/null || { echo "需要 curl" >&2; exit 1; }
if [[ -z "$JOIN" && ! -f "$CONFIG" ]]; then
  echo "本机还没有加入：请在管理后台复制带 --join 的完整命令" >&2
  exit 1
fi

case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) echo "不支持的架构: $(uname -m)" >&2; exit 1 ;;
esac

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

echo "==> 下载 meshrelay（linux/$ARCH）"
curl -fsSL "$SERVER/relay/download/meshrelay-linux-$ARCH" -o "$TMP/meshrelay"
curl -fsSL "$SERVER/relay/download/meshrelay-linux-$ARCH.sha256" -o "$TMP/meshrelay.sha256"
WANT="$(awk '{print $1}' "$TMP/meshrelay.sha256")"
GOT="$(sha256sum "$TMP/meshrelay" | awk '{print $1}')"
if [[ -z "$WANT" || "$WANT" != "$GOT" ]]; then
  echo "❌ 校验失败（期望 $WANT，实际 $GOT）" >&2
  exit 1
fi
chmod 0755 "$TMP/meshrelay"
echo "    版本 $("$TMP/meshrelay" version --short)"

echo "==> 安装程序"
systemctl stop meshrelay 2>/dev/null || true
# 程序放在单独的目录里：自动升级时只需要能写这个目录
install -d -m 0755 "$LIBDIR"
install -m 0755 "$TMP/meshrelay" "$LIBDIR/meshrelay"
ln -sf "$LIBDIR/meshrelay" /usr/local/bin/meshrelay
install -d -m 0700 /etc/meshrelay /var/lib/meshrelay

if [[ -n "$JOIN" ]]; then
  echo "==> 加入 $SERVER"
  "$LIBDIR/meshrelay" join -server "$SERVER" -token "$JOIN" -config "$CONFIG"
fi

PORT="" STUN=""
if PORTS="$("$LIBDIR/meshrelay" ports -config "$CONFIG" 2>/dev/null)"; then
  PORT="$(sed -n 1p <<<"$PORTS")"
  STUN="$(sed -n 2p <<<"$PORTS")"
fi

if [[ -n "$PORT" ]] && command -v ss >/dev/null; then
  echo "==> 检查端口 TCP $PORT"
  if ss -ltnH "( sport = :$PORT )" | grep -q .; then
    echo "    ⚠️  端口 $PORT 已被占用（可以在管理后台把节点地址改成其他端口）："
    ss -ltnpH "( sport = :$PORT )" | sed 's/^/      /'
    exit 1
  fi
fi

cat > /etc/systemd/system/meshrelay.service <<EOF
[Unit]
Description=MeshNet relay node
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=$LIBDIR/meshrelay run -config $CONFIG -state-dir /var/lib/meshrelay
# 端口变化或升级完成后程序会退出，由 systemd 重新启动
Restart=always
RestartSec=3
LimitNOFILE=65536
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=/etc/meshrelay /var/lib/meshrelay $LIBDIR
PrivateTmp=true

[Install]
WantedBy=multi-user.target
EOF

echo "==> 启动服务"
systemctl daemon-reload
systemctl enable meshrelay >/dev/null 2>&1
systemctl restart meshrelay

# 旧版本配置里没有端口信息：等程序启动后从主服务器取回
for _ in $(seq 1 20); do
  [[ -n "$PORT" ]] && break
  sleep 1
  if PORTS="$("$LIBDIR/meshrelay" ports -config "$CONFIG" 2>/dev/null)"; then
    PORT="$(sed -n 1p <<<"$PORTS")"
    STUN="$(sed -n 2p <<<"$PORTS")"
  fi
done
[[ -n "$PORT" ]] || { echo "❌ 无法取得节点端口，最近的日志："; journalctl -u meshrelay -n 30 --no-pager; exit 1; }

OPEN="TCP $PORT"
[[ "${STUN:-0}" != 0 ]] && OPEN="$OPEN、UDP $STUN"
echo "==> 放行防火墙端口（$OPEN）"
if command -v ufw >/dev/null && ufw status | grep -q "Status: active"; then
  ufw allow "$PORT/tcp" >/dev/null
  [[ "${STUN:-0}" != 0 ]] && ufw allow "$STUN/udp" >/dev/null
  echo "    ufw 已放行"
elif command -v firewall-cmd >/dev/null && firewall-cmd --state >/dev/null 2>&1; then
  firewall-cmd --permanent --add-port="$PORT/tcp" >/dev/null
  [[ "${STUN:-0}" != 0 ]] && firewall-cmd --permanent --add-port="$STUN/udp" >/dev/null
  firewall-cmd --reload >/dev/null
  echo "    firewalld 已放行"
else
  echo "    系统防火墙未启用"
fi
echo "    ⚠️  云服务器的安全组需要在控制台放行 $OPEN"

ok=""
for _ in $(seq 1 20); do
  if curl -fsSk --max-time 3 "https://127.0.0.1:$PORT/health" >/dev/null 2>&1 ||
     curl -fsS --max-time 3 "http://127.0.0.1:$PORT/health" >/dev/null 2>&1; then
    ok=1; break
  fi
  sleep 1
done
if [[ -z "$ok" ]]; then
  echo "❌ 服务未正常启动，最近的日志："
  journalctl -u meshrelay -n 30 --no-pager
  exit 1
fi

echo
echo "✅ 中继节点已安装，几秒后会在管理后台显示为在线"
echo "   之后修改端口、停用、删除都在管理后台进行，程序会自动升级"
echo
echo "常用命令："
echo "  journalctl -u meshrelay -f      查看日志"
echo "  systemctl restart meshrelay     重启"
