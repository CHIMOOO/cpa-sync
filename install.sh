#!/usr/bin/env bash
# cpa-sync installer for Linux with systemd.
#
# Master (the public server whose CPA is the source of truth):
#   curl -fsSL https://raw.githubusercontent.com/CHIMOOO/cpa-sync/main/install.sh | sudo bash -s -- master
#
# Follower (copy the exact command from the master's page; it downloads from the master,
# so the intranet server does not need GitHub):
#   curl -fsSL http://<master>:8320/install.sh | sudo bash -s -- follower --master http://<master>:8320 --secret '<sync secret>'
#
# The CPA address and management key can be filled in on the web page after
# installing; the installer prints the page's address and login password.
#
# Options:
#   --cpa-url URL         this server's CLIProxyAPI (default http://127.0.0.1:8317)
#   --cpa-key KEY         this server's CPA management key, in plaintext (optional)
#   --master URL          follower: the master's URL
#   --secret SECRET       follower: the master's sync secret
#   --name NAME           node name (default: host name)
#   --listen ADDR         listen address (default :8320)
#   --public-url URL      master: URL followers use, shown in the follower command
#   --admin-password PW   web page password (generated when omitted)
#   --version vX.Y.Z      release to install from GitHub (default: latest)
#   --reconfigure         rewrite /etc/cpa-sync/config.yaml even if it exists
#   --uninstall           stop and remove the service and binary (keeps config and data)
# Environment:
#   GITHUB_PROXY          prefix for GitHub downloads, e.g. https://ghproxy.example/
set -euo pipefail

REPO="CHIMOOO/cpa-sync"
BIN="/usr/local/bin/cpa-sync"
CONF_DIR="/etc/cpa-sync"
CONF="$CONF_DIR/config.yaml"
DATA_DIR="/var/lib/cpa-sync"
UNIT="/etc/systemd/system/cpa-sync.service"
SERVICE_USER="cpa-sync"

MODE=""
CPA_URL="http://127.0.0.1:8317"
CPA_KEY=""
MASTER=""
SECRET=""
NAME=""
LISTEN=""
PUBLIC_URL=""
ADMIN_PASSWORD=""
VERSION="latest"
RECONFIGURE=0
UNINSTALL=0

die() { echo "错误：$*" >&2; exit 1; }
info() { echo "==> $*"; }

while [ $# -gt 0 ]; do
  case "$1" in
    master|follower) MODE="$1" ;;
    --cpa-url) CPA_URL="$2"; shift ;;
    --cpa-key) CPA_KEY="$2"; shift ;;
    --master) MASTER="${2%/}"; shift ;;
    --secret) SECRET="$2"; shift ;;
    --name) NAME="$2"; shift ;;
    --listen) LISTEN="$2"; shift ;;
    --public-url) PUBLIC_URL="${2%/}"; shift ;;
    --admin-password) ADMIN_PASSWORD="$2"; shift ;;
    --version) VERSION="$2"; shift ;;
    --reconfigure) RECONFIGURE=1 ;;
    --uninstall) UNINSTALL=1 ;;
    -h|--help) sed -n '2,30p' "$0" 2>/dev/null || true; exit 0 ;;
    *) die "未知参数 $1" ;;
  esac
  shift
done

[ "$(id -u)" -eq 0 ] || die "请用 root 运行（在命令前加 sudo）"
command -v systemctl >/dev/null || die "需要 systemd；其它环境请用 Docker 部署，见 README"

if [ "$UNINSTALL" -eq 1 ]; then
  systemctl disable --now cpa-sync 2>/dev/null || true
  rm -f "$UNIT" "$BIN"
  systemctl daemon-reload
  info "已卸载程序和服务；配置 $CONF_DIR 与数据 $DATA_DIR 保留"
  exit 0
fi

case "$(uname -s)" in
  Linux) OS=linux ;;
  *) die "只支持 Linux，当前系统 $(uname -s)" ;;
esac
case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) die "不支持的 CPU 架构 $(uname -m)" ;;
esac

download() { # download URL FILE
  if command -v curl >/dev/null; then
    curl -fsSL --retry 2 -o "$2" "$1"
  else
    wget -qO "$2" "$1"
  fi
}

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
got=0
if [ -n "$MASTER" ]; then
  info "从主端下载程序 $MASTER"
  if download "$MASTER/download/cpa-sync?os=$OS&arch=$ARCH" "$TMP/cpa-sync" 2>/dev/null; then got=1; else info "主端没有 $OS/$ARCH 的程序，改从 GitHub 下载"; fi
fi
if [ "$got" -eq 0 ]; then
  if [ "$VERSION" = "latest" ]; then
    URL="https://github.com/$REPO/releases/latest/download/cpa-sync-$OS-$ARCH"
  else
    URL="https://github.com/$REPO/releases/download/$VERSION/cpa-sync-$OS-$ARCH"
  fi
  URL="${GITHUB_PROXY:-}$URL"
  info "下载 $URL"
  download "$URL" "$TMP/cpa-sync" || die "下载失败；内网机器请用主端页面上给出的命令，或设置 GITHUB_PROXY"
fi
chmod 0755 "$TMP/cpa-sync"
"$TMP/cpa-sync" version >/dev/null || die "下载的程序无法运行"

if ! id "$SERVICE_USER" >/dev/null 2>&1; then
  if command -v useradd >/dev/null; then
    useradd --system --home-dir "$DATA_DIR" --shell /usr/sbin/nologin "$SERVICE_USER" 2>/dev/null || true
  fi
fi
id "$SERVICE_USER" >/dev/null 2>&1 || SERVICE_USER=root

was_active=0
systemctl is-active --quiet cpa-sync 2>/dev/null && was_active=1
install -m 0755 "$TMP/cpa-sync" "$BIN"
info "已安装 $("$BIN" version) 到 $BIN"

mkdir -p "$CONF_DIR" "$DATA_DIR"
WROTE_CONFIG=0
if [ ! -f "$CONF" ] || [ "$RECONFIGURE" -eq 1 ]; then
  [ -n "$MODE" ] || die "首次安装需要指定 master 或 follower"
  if [ "$MODE" = "follower" ]; then
    [ -n "$MASTER" ] || die "follower 需要 --master"
    [ -n "$SECRET" ] || die "follower 需要 --secret（在主端页面上复制）"
  fi
  args=(init -mode "$MODE" -out "$CONF" -cpa-url "$CPA_URL" -cpa-key "$CPA_KEY" -data-dir "$DATA_DIR" -force)
  [ -n "$NAME" ] && args+=(-name "$NAME")
  [ -n "$LISTEN" ] && args+=(-listen "$LISTEN")
  [ -n "$MASTER" ] && args+=(-master "$MASTER")
  [ -n "$SECRET" ] && args+=(-secret "$SECRET")
  [ -n "$PUBLIC_URL" ] && args+=(-public-url "$PUBLIC_URL")
  [ -n "$ADMIN_PASSWORD" ] && args+=(-admin-password "$ADMIN_PASSWORD")
  "$BIN" "${args[@]}" > "$TMP/init.txt"
  WROTE_CONFIG=1
else
  info "保留已有配置 $CONF（需要重写时加 --reconfigure）"
fi
chown -R "$SERVICE_USER" "$CONF_DIR" "$DATA_DIR"
chmod 0700 "$CONF_DIR" "$DATA_DIR"
chmod 0600 "$CONF"

cat > "$UNIT" <<EOF
[Unit]
Description=cpa-sync (CLIProxyAPI configuration sync)
After=network-online.target
Wants=network-online.target

[Service]
User=$SERVICE_USER
ExecStart=$BIN run -config $CONF
Restart=always
RestartSec=5
NoNewPrivileges=true
ProtectSystem=full
ReadWritePaths=$CONF_DIR $DATA_DIR

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable cpa-sync >/dev/null 2>&1
if [ "$was_active" -eq 1 ] || [ "$WROTE_CONFIG" -eq 1 ]; then
  systemctl restart cpa-sync
else
  systemctl start cpa-sync
fi
sleep 1
systemctl is-active --quiet cpa-sync || { journalctl -u cpa-sync -n 30 --no-pager || true; die "服务没有启动成功，见上面的日志"; }

declare -A INFO=()
while IFS='=' read -r key value; do
  [ -n "$key" ] && INFO["$key"]="$value"
done < <("$BIN" info -config "$CONF" 2>/dev/null || true)
MODE="${INFO[mode]:-$MODE}"
listen="${INFO[listen]:-:8320}"
port="${listen##*:}"
host="${listen%:*}"
scheme=http
[ "${INFO[tls]:-false}" = "true" ] && scheme=https

# Addresses of this machine: its global IPv4 addresses (container bridges
# skipped) and, for the master, the address the internet sees.
local_ips=()
if command -v ip >/dev/null; then
  while read -r ifname addr; do
    case "$ifname" in docker*|br-*|veth*|virbr*|cni*|flannel*|cali*|tun*|tailscale*|lo) continue ;; esac
    local_ips+=("${addr%/*}")
  done < <(ip -4 -o addr show scope global 2>/dev/null | awk '{print $2, $4}')
fi
if [ "${#local_ips[@]}" -eq 0 ] && command -v hostname >/dev/null; then
  for addr in $(hostname -I 2>/dev/null); do
    case "$addr" in *:*) ;; *) local_ips+=("$addr") ;; esac
  done
fi
public_ip=""
if [ "$MODE" = "master" ]; then
  for service in https://api.ipify.org https://ifconfig.me/ip https://ipv4.icanhazip.com; do
    if command -v curl >/dev/null; then
      candidate="$(curl -4fsS --max-time 4 "$service" 2>/dev/null | tr -d '[:space:]' || true)"
    else
      candidate="$(wget -4qO- --timeout=4 "$service" 2>/dev/null | tr -d '[:space:]' || true)"
    fi
    if [[ "$candidate" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ ]]; then public_ip="$candidate"; break; fi
  done
fi

urls=()
if [ "$host" = "127.0.0.1" ] || [ "$host" = "localhost" ]; then
  urls+=("$scheme://127.0.0.1:$port/   （只监听本机）")
elif [ -n "$host" ] && [ "$host" != "0.0.0.0" ] && [ "$host" != "::" ] && [ "$host" != "[::]" ]; then
  urls+=("$scheme://$host:$port/")
else
  [ -n "${INFO[public_url]:-}" ] && urls+=("${INFO[public_url]}/   （配置的公网地址）")
  if [ -n "$public_ip" ]; then
    urls+=("$scheme://$public_ip:$port/   （公网 IP）")
  fi
  for addr in ${local_ips[@]+"${local_ips[@]}"}; do
    [ "$addr" = "$public_ip" ] && continue
    urls+=("$scheme://$addr:$port/   （本机网卡）")
  done
  [ "${#urls[@]}" -eq 0 ] && urls+=("$scheme://<这台服务器的 IP>:$port/")
fi

line="=================================================================="
echo
echo "$line"
if [ "$MODE" = "master" ]; then
  echo " cpa-sync 主端已运行（$("$BIN" version)）"
else
  echo " cpa-sync 内网节点已运行（$("$BIN" version)），主端 ${INFO[master_url]:-$MASTER}"
fi
echo
echo " 管理页面："
for url in "${urls[@]}"; do echo "   $url"; done
echo
echo " 登录密码：${INFO[admin_password]:-（读不到，见 $CONF 的 admin_password）}"
echo "           这是 cpa-sync 自己的密码，不是 CPA 的管理密钥；可以登录后在「设置」里修改"
echo
if [ "${INFO[cpa_configured]:-false}" = "true" ]; then
  echo " 本机 CPA：${INFO[cpa_url]:-}（已填写管理密钥）"
else
  echo " 本机 CPA：还没有填写管理密钥。登录页面后在「设置」里填写 CPA 地址和管理密钥。"
fi
if [ "$MODE" = "master" ]; then
  echo
  echo " 下一步：在「概览」展开「添加内网节点」，复制命令到内网服务器上运行。"
  [ "$scheme" = "http" ] && echo " 建议给主端套一层 HTTPS（见 README），否则登录密码会明文经过公网。"
fi
if [ "$host" = "127.0.0.1" ] || [ "$host" = "localhost" ]; then
  echo
  echo " 页面只监听本机：ssh -L $port:127.0.0.1:$port 这台服务器 后在浏览器打开，"
  echo " 或把 $CONF 里的 listen 改成 \":$port\" 后 systemctl restart cpa-sync。"
fi
echo
echo " 服务：systemctl status cpa-sync    日志：journalctl -u cpa-sync -f"
echo "$line"
