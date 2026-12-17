#!/usr/bin/env bash
# MeshNet 服务端一键安装（Linux + systemd）
#
# 用法（在 VPS 上以 root 执行，脚本与 meshcontrol-linux-* 二进制放在同一目录）：
#
#   CDN 回源模式（域名接入 CDN / 边缘加速，HTTPS 由 CDN 负责，服务端提供 HTTP）：
#     bash install-server.sh --cdn <域名> [回源端口，默认 80]
#
#   直连模式（域名直接解析到本机，服务端自动申请 Let's Encrypt 证书）：
#     bash install-server.sh --domain <域名> [证书提醒邮箱]
#
#   指定管理员账号（首次部署时：这个名字在网页上注册后即成为管理员，多个用逗号分隔）：
#     MESH_ADMIN=你的用户名 bash install-server.sh ...
#
#   CDN 回源时携带真实客户端地址的请求头（用于登录限速；阿里云 ESA 需在“托管转换”中开启）：
#     MESH_CLIENT_IP_HEADER=Ali-Real-Client-Ip bash install-server.sh --cdn ...
set -euo pipefail

MODE="${1:-}"
DOMAIN="${2:-}"
if [[ "$MODE" != "--cdn" && "$MODE" != "--domain" ]] || [[ -z "$DOMAIN" ]]; then
  sed -n '2,16p' "$0" | sed 's/^# \{0,1\}//'
  exit 1
fi
if [[ $EUID -ne 0 ]]; then
  echo "请用 root 运行（sudo bash $0 $*）" >&2
  exit 1
fi
command -v systemctl >/dev/null || { echo "需要 systemd" >&2; exit 1; }

HERE="$(cd "$(dirname "$0")" && pwd)"
case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) echo "不支持的架构: $(uname -m)" >&2; exit 1 ;;
esac
BIN="$HERE/meshcontrol-linux-$ARCH"
[[ -f "$BIN" ]] || BIN="$HERE/meshcontrol"
[[ -f "$BIN" ]] || { echo "找不到 $HERE/meshcontrol-linux-$ARCH" >&2; exit 1; }

if [[ "$MODE" == "--cdn" ]]; then
  PORT="${3:-80}"
  PORTS=("$PORT")
  # CDN 回源是 HTTP 且不一定带协议头，告诉服务端对外地址是 HTTPS（用于生成网址和 Secure Cookie）
  ARGS="-listen :$PORT -public-url https://$DOMAIN"
else
  EMAIL="${3:-}"
  PORTS=(80 443)
  ARGS="-domain $DOMAIN -cert-dir /var/lib/meshcontrol/certs"
  [[ -n "$EMAIL" ]] && ARGS="$ARGS -acme-email $EMAIL"

  echo "==> 检查域名解析"
  PUBLIC_IP="$(curl -4 -s --max-time 5 https://api.ipify.org || true)"
  DNS_IP="$(getent ahostsv4 "$DOMAIN" 2>/dev/null | awk 'NR==1{print $1}' || true)"
  echo "    本机公网 IP: ${PUBLIC_IP:-未知}    $DOMAIN 解析到: ${DNS_IP:-未解析}"
  if [[ -n "$PUBLIC_IP" && "$DNS_IP" != "$PUBLIC_IP" ]]; then
    echo "    ⚠️  域名没有解析到本机，证书将申请失败（如果域名接入了 CDN，请改用 --cdn 模式）。"
    exit 1
  fi
fi

echo "==> 检查端口 ${PORTS[*]}"
if command -v ss >/dev/null && ! systemctl is-active --quiet meshcontrol; then
  for p in "${PORTS[@]}"; do
    if ss -ltnH "( sport = :$p )" | grep -q .; then
      echo "    ⚠️  端口 $p 已被占用："
      ss -ltnpH "( sport = :$p )" | sed 's/^/      /'
      exit 1
    fi
  done
fi

echo "==> 安装程序"
systemctl stop meshcontrol 2>/dev/null || true
install -m 0755 "$BIN" /usr/local/bin/meshcontrol
# 中继节点程序：独立中继节点安装时从本服务器下载（管理后台"中继节点"页）
install -d -m 0755 /usr/local/share/meshnet
for a in amd64 arm64; do
  if [[ -f "$HERE/meshrelay-linux-$a" ]]; then
    install -m 0644 "$HERE/meshrelay-linux-$a" /usr/local/share/meshnet/
  fi
done
id meshcontrol >/dev/null 2>&1 || useradd --system --home-dir /var/lib/meshcontrol --shell /usr/sbin/nologin meshcontrol
install -d -o meshcontrol -g meshcontrol -m 0700 /var/lib/meshcontrol

# 保留已有配置中的注册开关与管理员（注册开关首次启动后以管理后台的设置为准）
SIGNUP=true
ADMINS="${MESH_ADMIN:-}"
if [[ -f /etc/meshcontrol.env ]]; then
  grep -q -- "^ARGS=.*-signup=false" /etc/meshcontrol.env && SIGNUP=false
  if [[ -z "$ADMINS" ]]; then
    ADMINS="$(sed -n 's/^ARGS=.*-admin \([^ ]*\).*/\1/p' /etc/meshcontrol.env)"
  fi
fi
[[ -n "$ADMINS" ]] && ARGS="$ARGS -admin $ADMINS"
# 保留手工添加的其他参数
IPHEADER="${MESH_CLIENT_IP_HEADER:-}"
EXTRA=""
if [[ -f /etc/meshcontrol.env ]]; then
  [[ -z "$IPHEADER" ]] && IPHEADER="$(sed -n 's/^ARGS=.*-client-ip-header \([^ ]*\).*/\1/p' /etc/meshcontrol.env)"
  MAXDEV="$(sed -n 's/^ARGS=.*-max-devices \([^ ]*\).*/\1/p' /etc/meshcontrol.env)"
  [[ -n "$MAXDEV" ]] && EXTRA="$EXTRA -max-devices $MAXDEV"
  grep -q -- "^ARGS=.*-allow-public-routes" /etc/meshcontrol.env && EXTRA="$EXTRA -allow-public-routes"
fi
[[ -n "$IPHEADER" ]] && ARGS="$ARGS -client-ip-header $IPHEADER"
ARGS="$ARGS$EXTRA"
cat > /etc/meshcontrol.env <<EOF
# MeshNet 服务端参数，修改后执行 systemctl restart meshcontrol 生效
# 域名: ${DOMAIN}（模式: ${MODE#--}）
# -admin 只在还没有管理员时生效（之后在管理后台增删管理员）；是否开放注册在管理后台"设置"页修改
# 可选：-client-ip-header <请求头> 真实客户端地址；-max-devices <N> 每账号设备上限（默认 100）；
#       -allow-public-routes 允许子网路由转发公网网段（默认只允许私网网段）
ARGS=$ARGS -signup=$SIGNUP -prefix 10.88.0.0/16
EOF

cat > /etc/systemd/system/meshcontrol.service <<'EOF'
[Unit]
Description=MeshNet control server and relay
After=network-online.target
Wants=network-online.target

[Service]
User=meshcontrol
Group=meshcontrol
EnvironmentFile=/etc/meshcontrol.env
ExecStart=/usr/local/bin/meshcontrol $ARGS -data /var/lib/meshcontrol/data.db
Restart=always
RestartSec=3
LimitNOFILE=65536
# 允许非 root 用户监听 80/443
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=/var/lib/meshcontrol
PrivateTmp=true

[Install]
WantedBy=multi-user.target
EOF

echo "==> 放行防火墙端口"
if command -v ufw >/dev/null && ufw status | grep -q "Status: active"; then
  for p in "${PORTS[@]}"; do ufw allow "$p/tcp" >/dev/null; done
  echo "    ufw 已放行 ${PORTS[*]}"
elif command -v firewall-cmd >/dev/null && firewall-cmd --state >/dev/null 2>&1; then
  for p in "${PORTS[@]}"; do firewall-cmd --permanent --add-port="$p/tcp" >/dev/null; done
  firewall-cmd --reload >/dev/null
  echo "    firewalld 已放行 ${PORTS[*]}"
else
  echo "    系统防火墙未启用（云服务器安全组需在控制台放行 ${PORTS[*]}）"
fi

echo "==> 启动服务"
systemctl daemon-reload
systemctl enable meshcontrol >/dev/null 2>&1
systemctl restart meshcontrol
sleep 2

if [[ "$MODE" == "--cdn" ]]; then
  URL="http://127.0.0.1:$PORT/"
  CHECK="本机回源端口"
else
  URL="https://$DOMAIN/"
  CHECK="HTTPS（首次会申请证书，可能需要几秒）"
fi
echo "==> 测试 $CHECK"
ok=""
for _ in $(seq 1 15); do
  if out="$(curl -s --max-time 5 "$URL")" && [[ "$out" == *MeshNet* ]]; then ok=1; break; fi
  sleep 2
done
if [[ -z "$ok" ]]; then
  echo "❌ 服务未正常响应，最近的日志："
  journalctl -u meshcontrol -n 30 --no-pager
  exit 1
fi

echo
echo "✅ 安装成功"
if [[ "$MODE" == "--cdn" ]]; then
  echo "   CDN 回源地址：本机公网 IP，HTTP 协议，端口 $PORT"
  echo "   CDN 需要：开启 WebSocket / 所有路径不缓存 / 回源读超时 ≥ 30 秒"
fi
echo
if [[ -n "$ADMINS" ]]; then
  echo "管理后台：https://$DOMAIN/admin/（管理员：${ADMINS}）"
else
  echo "管理后台：未指定管理员。用 MESH_ADMIN=你的用户名 重新运行本脚本即可开启"
fi
echo
echo "用户面板：https://$DOMAIN/user/（注册账号、批准设备登录、管理自己的设备）"
echo
echo "客户端连接命令（首次会打开浏览器批准登录）："
echo "  sudo ./meshnet up --server https://$DOMAIN"
echo
echo "常用命令："
echo "  journalctl -u meshcontrol -f      查看日志"
echo "  systemctl restart meshcontrol     重启"
echo "  vi /etc/meshcontrol.env           修改参数（如关闭注册）"
