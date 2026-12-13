#!/usr/bin/env bash
# 编译发布包到 dist/。用法：
#   ./build.sh                 全部（需要在 macOS 上运行：桌面客户端的 macOS 版需要 cgo）
#   ./build.sh server linux windows   只编译指定部分（Linux / macOS 上都能运行，GitHub Actions 用）
#   ./build.sh macos           只编译 macOS 部分（需要 macOS + Xcode 命令行工具）
#
# 产物：
#   dist/meshnet-server.tar.gz               Linux 服务端（amd64/arm64）+ 中继节点程序 + 安装脚本
#   dist/MeshNet-macos.dmg                   macOS 安装镜像：打开后把 MeshNet.app 拖进“应用程序”（网页下载用）
#   dist/MeshNet-macos.zip                   macOS 桌面客户端 MeshNet.app 的压缩包（客户端自动更新用）
#   dist/macos/meshnet, meshprobe            macOS 命令行（Intel + Apple 芯片通用）
#   dist/MeshNet-Setup-windows-{amd64,arm64}.exe  Windows 安装程序：安装到当前用户、创建桌面快捷方式、安装后台服务（网页下载用）
#   dist/meshnet-windows-{amd64,arm64}.zip   Windows 免安装压缩包：meshnet-gui.exe + meshnet.exe + wintun.dll + MeshNet.bat（客户端自动更新用）
#   dist/meshnet-linux-{amd64,arm64}.tar.gz  Linux 命令行（含终端界面 meshnet tui）
#
# 版本号来自 VERSION 文件（语义化版本，如 0.4.0），也可以用环境变量 MESHNET_VERSION 覆盖。
# 客户端用它和服务端发布的版本比较、提示更新。
set -euo pipefail
cd "$(dirname "$0")"
# 国内访问 proxy.golang.org 经常失败；已设置 GOPROXY 时沿用
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"

VERSION="${MESHNET_VERSION:-$(tr -d '[:space:]' < VERSION)}"
GOFLAGS_BUILD=(-trimpath -ldflags "-s -w -X main.version=$VERSION")

WINTUN_URL=https://www.wintun.net/builds/wintun-0.14.1.zip
WINTUN_SHA256=07c256185d6ee3652e09fa55c0b673e2624b565e02c4b9091c79ca7d2f24ef51
WINTUN_ZIP=dist/.cache/wintun-0.14.1.zip

targets=("$@")
if [[ ${#targets[@]} -eq 0 ]]; then
  targets=(server linux macos windows)
fi
for t in "${targets[@]}"; do
  case $t in server|linux|macos|windows) ;; *) echo "未知目标：${t}（可选 server linux macos windows）" >&2; exit 2 ;; esac
done
want() { [[ " ${targets[*]} " == *" $1 "* ]]; }

# 打包 tar.gz：macOS 的 bsdtar 不要带上扩展属性；GNU tar 统一文件属主
mktar() {
  if tar --version 2>/dev/null | grep -q bsdtar; then
    COPYFILE_DISABLE=1 tar --no-mac-metadata --no-xattrs "$@"
  else
    tar --owner=0 --group=0 "$@"
  fi
}

sha256_check() {
  if command -v shasum >/dev/null; then
    echo "$1  $2" | shasum -a 256 -c --quiet
  else
    echo "$1  $2" | sha256sum -c --quiet
  fi
}

mkdir -p dist/.cache dist/.tmp

if want server; then
  echo "==> 服务端"
  rm -rf dist/server && mkdir -p dist/server
  for arch in amd64 arm64; do
    GOOS=linux GOARCH=$arch CGO_ENABLED=0 go build "${GOFLAGS_BUILD[@]}" -o dist/server/meshcontrol-linux-$arch ./cmd/meshcontrol
    # 独立中继节点程序：随服务端安装到 /usr/local/share/meshnet，节点从控制服务器下载
    GOOS=linux GOARCH=$arch CGO_ENABLED=0 go build "${GOFLAGS_BUILD[@]}" -o dist/server/meshrelay-linux-$arch ./cmd/meshrelay
  done
  cp deploy/install-server.sh dist/server/
  mktar -C dist -czf dist/meshnet-server.tar.gz server
fi

if want linux; then
  echo "==> Linux 客户端"
  for arch in amd64 arm64; do
    d=dist/meshnet-linux-$arch
    rm -rf "$d" && mkdir -p "$d"
    for cmd in meshnet meshprobe; do
      GOOS=linux GOARCH=$arch CGO_ENABLED=0 go build "${GOFLAGS_BUILD[@]}" -o "$d/$cmd" ./cmd/$cmd
    done
    mktar -C dist -czf dist/meshnet-linux-$arch.tar.gz meshnet-linux-$arch
  done
fi

if want macos; then
  if [[ "$(uname)" != Darwin ]]; then
    echo "macOS 部分需要在 macOS 上编译" >&2
    exit 1
  fi
  echo "==> macOS 命令行"
  mkdir -p dist/macos
  for cmd in meshnet meshprobe; do
    for arch in amd64 arm64; do
      GOOS=darwin GOARCH=$arch CGO_ENABLED=0 go build "${GOFLAGS_BUILD[@]}" -o dist/.tmp/$cmd-$arch ./cmd/$cmd
    done
    lipo -create -output dist/macos/$cmd dist/.tmp/$cmd-amd64 dist/.tmp/$cmd-arm64
  done

  echo "==> macOS 桌面客户端 MeshNet.app"
  # Wails 在 macOS 上需要 cgo；Intel 版用 clang -arch x86_64 交叉编译
  export MACOSX_DEPLOYMENT_TARGET=11.0
  for arch in amd64 arm64; do
    cc_arch=$([[ $arch == amd64 ]] && echo x86_64 || echo arm64)
    CGO_ENABLED=1 GOOS=darwin GOARCH=$arch CC="clang -arch $cc_arch" \
      CGO_CFLAGS="-mmacosx-version-min=11.0" CGO_LDFLAGS="-mmacosx-version-min=11.0" \
      go build "${GOFLAGS_BUILD[@]}" -o dist/.tmp/meshnet-gui-$arch ./cmd/meshnet-gui
  done
  app=dist/macos/MeshNet.app
  rm -rf "$app" && mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"
  lipo -create -output "$app/Contents/MacOS/meshnet-gui" dist/.tmp/meshnet-gui-amd64 dist/.tmp/meshnet-gui-arm64
  cp dist/macos/meshnet "$app/Contents/MacOS/meshnet"
  "$app/Contents/MacOS/meshnet-gui" --write-iconset dist/.tmp/MeshNet.iconset
  iconutil -c icns -o "$app/Contents/Resources/MeshNet.icns" dist/.tmp/MeshNet.iconset
  sed "s/__VERSION__/${VERSION}/g" deploy/macos/Info.plist > "$app/Contents/Info.plist"
  codesign --force --deep -s - "$app" 2>/dev/null || echo "（跳过临时签名）"
  # zip 供客户端自动更新；dmg 是网页下载用的拖拽安装镜像
  (cd dist/macos && rm -f ../MeshNet-macos.zip && ditto -c -k --keepParent MeshNet.app ../MeshNet-macos.zip)
  echo "==> macOS 安装镜像 MeshNet-macos.dmg"
  go run ./tools/mkdmg -app "$app" -out dist/MeshNet-macos.dmg
fi

if want windows; then
  if [[ ! -f "$WINTUN_ZIP" ]]; then
    echo "==> 下载 wintun"
    curl -fsSL -o "$WINTUN_ZIP" "$WINTUN_URL"
  fi
  sha256_check "$WINTUN_SHA256" "$WINTUN_ZIP"
  echo "==> Windows"
  for arch in amd64 arm64; do
    d=dist/meshnet-windows-$arch
    rm -rf "$d" && mkdir -p "$d"
    for cmd in meshnet meshprobe; do
      GOOS=windows GOARCH=$arch CGO_ENABLED=0 go build "${GOFLAGS_BUILD[@]}" -o "$d/$cmd.exe" ./cmd/$cmd
    done
    # 桌面程序：Windows 上 Wails 不需要 cgo；-H windowsgui 让它启动时不弹命令行窗口
    GOOS=windows GOARCH=$arch CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -H windowsgui -X main.version=$VERSION" -o "$d/meshnet-gui.exe" ./cmd/meshnet-gui
    unzip -p "$WINTUN_ZIP" "wintun/bin/$arch/wintun.dll" > "$d/wintun.dll"
    cp deploy/windows/MeshNet.bat "$d/"
    (cd dist && rm -f meshnet-windows-$arch.zip && zip -qr meshnet-windows-$arch.zip meshnet-windows-$arch)
    # 安装程序 = 本体 + 压缩包 + 结尾标记（20 位十进制的压缩包长度 + MESHNET-SETUP-V1），见 cmd/meshnet-setup
    mkdir -p dist/.tmp
    GOOS=windows GOARCH=$arch CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -H windowsgui -X main.version=$VERSION" -o dist/.tmp/meshnet-setup-$arch.exe ./cmd/meshnet-setup
    setup=dist/MeshNet-Setup-windows-$arch.exe
    cat dist/.tmp/meshnet-setup-$arch.exe dist/meshnet-windows-$arch.zip > "$setup"
    printf '%020d%s' "$(wc -c < dist/meshnet-windows-$arch.zip | tr -d ' ')" MESHNET-SETUP-V1 >> "$setup"
  done
fi

rm -rf dist/.tmp
echo "==> 完成（版本 ${VERSION}）"
ls -lh dist/*.tar.gz dist/*.zip dist/*.dmg dist/*.exe 2>/dev/null || true
