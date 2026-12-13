#!/usr/bin/env bash
# MeshNet 中继节点一键安装（Linux + systemd），由控制服务器提供。
#
# 在管理后台"中继节点"页添加节点后，复制加入命令到节点服务器上以 root 执行：
#
#   curl -fsSL __MESHNET_SERVER__/relay/install.sh | sudo bash -s -- --join <加入令牌>
#
# 升级节点程序（保留已有配置）：
#
#   curl -fsSL __MESHNET_SERVER__/relay/install.sh | sudo bash
#
# 节点需要：域名解析到本机、开放 TCP 80 和 443（自动申请 Let's Encrypt 证书）。
set -euo pipefail

SERVER="__MESHNET_SERVER__"
JOIN=""
CONFIG=/etc/meshrelay/config.json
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
"$TMP/meshrelay" version >/dev/null

echo "==> 安装程序"
systemctl stop meshrelay 2>/dev/null || true
install -m 0755 "$TMP/meshrelay" /usr/local/bin/meshrelay
install -d -m 0700 /etc/meshrelay /var/lib/meshrelay

if [[ -n "$JOIN" ]]; then
  echo "==> 加入 $SERVER"
  /usr/local/bin/meshrelay join -server "$SERVER" -token "$JOIN" -config "$CONFIG"
fi

echo "==> 检查端口 80 / 443"
if command -v ss >/dev/null; then
  for p in 80 443; do
    if ss -ltnH "( sport = :$p )" | grep -q .; then
      echo "    ⚠️  端口 $p 已被占用："
      ss -ltnpH "( sport = :$p )" | sed 's/^/      /'
      exit 1
    fi
  done
fi

cat > /etc/systemd/system/meshrelay.service <<EOF
[Unit]
Description=MeshNet relay node
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=/usr/local/bin/meshrelay run -config $CONFIG -cert-dir /var/lib/meshrelay/certs
Restart=always
RestartSec=3
LimitNOFILE=65536
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=/etc/meshrelay /var/lib/meshrelay
PrivateTmp=true

[Install]
WantedBy=multi-user.target
EOF

echo "==> 放行防火墙端口"
if command -v ufw >/dev/null && ufw status | grep -q "Status: active"; then
  ufw allow 80/tcp >/dev/null; ufw allow 443/tcp >/dev/null
  echo "    ufw 已放行 80、443"
elif command -v firewall-cmd >/dev/null && firewall-cmd --state >/dev/null 2>&1; then
  firewall-cmd --permanent --add-port=80/tcp >/dev/null
  firewall-cmd --permanent --add-port=443/tcp >/dev/null
  firewall-cmd --reload >/dev/null
  echo "    firewalld 已放行 80、443"
else
  echo "    系统防火墙未启用（云服务器安全组需在控制台放行 TCP 80、443）"
fi

echo "==> 启动服务"
systemctl daemon-reload
systemctl enable meshrelay >/dev/null 2>&1
systemctl restart meshrelay

ok=""
for _ in $(seq 1 20); do
  if curl -fsS --max-time 3 http://127.0.0.1:80/health >/dev/null 2>&1; then ok=1; break; fi
  sleep 1
done
if [[ -z "$ok" ]]; then
  echo "❌ 服务未正常启动，最近的日志："
  journalctl -u meshrelay -n 30 --no-pager
  exit 1
fi

echo
echo "✅ 中继节点已安装，几秒后会在管理后台显示为在线"
echo "   首次访问 HTTPS 时会自动申请证书，请确认域名已解析到本机"
echo
echo "常用命令："
echo "  journalctl -u meshrelay -f      查看日志"
echo "  systemctl restart meshrelay     重启"
