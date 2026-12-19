#!/usr/bin/env bash
# 构建带 with_v2ray_api 的 sing-box,产物供主控分发到节点。
#
# 不修改上游源码,只调整构建标签。构建标签使用精简集合而非上游默认标签:
# Phase 0 实测精简构建二进制 27.8MB / cgroup 实占 10MB,
# 完整默认标签 58.1MB / 27MB,对 128MB 节点差异明显。
set -euo pipefail

# 只有一支。
#
# V14 曾经有两支(正式版 1.13 与预览版 1.14):Snell 是 1.14 才有的入站,
# 而那时 1.14 只有 rc,面板因此按节点记"装的是哪一支"。1.14.0 打了 tag 之后
# 那一支就没有存在的理由了 —— 正式版本身就是 1.14,每台机器上都能建 Snell。
# 旧的 SINGBOX_CHANNEL=preview 直接报错而不是被静默忽略:照着旧文档敲命令的人
# 会以为自己构建出了一份单独的预览版,然后去找一个再也不存在的文件。
if [ -n "${SINGBOX_CHANNEL:-}" ] && [ "${SINGBOX_CHANNEL}" != "stable" ]; then
    echo "预览版通道已经撤掉:正式版就是 1.14,Snell 直接可用。去掉 SINGBOX_CHANNEL 重跑即可" >&2
    exit 1
fi

# 固定版本,禁止使用 latest。升级前需重新执行 Phase 0 的验证脚本。
# scripts/litebox-install.sh 从这一行读版本号,判断已有的构建要不要重来 ——
# 改写法时两处一起改。
SINGBOX_VERSION="${SINGBOX_VERSION:-v1.14.10}"
OUTPUT_DIR="${OUTPUT_DIR:-assets/singbox}"
WORK_DIR="${WORK_DIR:-.build/sing-box}"

# with_utls    —— REALITY 服务端实现已并入该标签(with_reality_server 在 1.13 已移除)
# with_v2ray_api —— 用户级流量统计,缺少它整套统计无从谈起
# badlinkname,tfogo_checklinkname0 —— 上游默认标签的一部分,与 -checklinkname=0 配套
# with_wireguard,with_gvisor —— WireGuard 端点(v25)。两个缺一不可:system=false 走的是 gVisor 用户态网络栈,
#   只带 with_wireguard 编得出来,启动时才报「gVisor is not included in this build」。
#   不需要 TUN 设备与额外权限,也不为 WireGuard 另外维护一支核心。实测(v1.14.10,同一工具链):
#   amd64 37.5 → 42.4 MB,arm64 34.9 → 39.6 MB;没有配置 WireGuard 时不创建任何设备、队列与协程。
# scripts/litebox-install.sh 从这一行读标签,判断已有的构建要不要重来 —— 改写法时两处一起改。
BUILD_TAGS="with_utls,with_v2ray_api,with_wireguard,with_gvisor,badlinkname,tfogo_checklinkname0"

VERSION_STRING="${SINGBOX_VERSION}-litebox"

echo "构建 sing-box ${SINGBOX_VERSION}"
echo "构建标签: ${BUILD_TAGS}"
echo

if [ ! -d "$WORK_DIR/.git" ]; then
    mkdir -p "$(dirname "$WORK_DIR")"
    git clone --depth 1 --branch "$SINGBOX_VERSION" \
        https://github.com/SagerNet/sing-box "$WORK_DIR"
else
    git -C "$WORK_DIR" fetch --depth 1 origin tag "$SINGBOX_VERSION"
    git -C "$WORK_DIR" checkout -q "$SINGBOX_VERSION"
fi

# 上游 LDFLAGS 必须原样带上,-checklinkname=0 与 badlinkname 标签配套,缺失会构建失败。
UPSTREAM_LDFLAGS="$(cat "$WORK_DIR/release/LDFLAGS")"
LDFLAGS="-X 'github.com/sagernet/sing-box/constant.Version=${VERSION_STRING}' ${UPSTREAM_LDFLAGS} -s -w -buildid="

# 给小内存机器上的 WireGuard 收紧两处缓冲(理由与实测数据见 singbox-overlay/ 里两个文件开头)。
# 用 -overlay 在编译时替换,不动源码目录:那里始终是上游标签的原样检出。
# 上游改了被插入的那一行时必须【停下来】而不是照常构建 —— 少了它的二进制版本号、标签都一样,
# 只有小内存机器在高并发下卡死或被 OOM 杀掉时才看得出来。
OVERLAY_SRC="$(cd "$(dirname "$0")/singbox-overlay" && pwd)"
OVERLAY_DIR="$(dirname "$WORK_DIR")/singbox-overlay"
# 相对路径以 go 命令的当前目录($WORK_DIR)为准。
OVERLAY_REL="../$(basename "$OVERLAY_DIR")"
mkdir -p "$OVERLAY_DIR"
OVERLAY_ENTRIES=""

# overlay_hook <上游文件> <锚点行> <插在锚点之前还是之后> <插入的代码> <新增文件的源> <新增文件在上游里的路径>
overlay_hook() {
    local upstream="$1" anchor="$2" where="$3" code="$4" extra="$5" target="$6"
    local patched
    patched="$(echo "$upstream" | tr '/' '_')"
    if [ "$(tr -d '\r' < "$WORK_DIR/$upstream" | grep -cxF "$anchor")" != 1 ]; then
        echo "错误:上游的 $upstream 变了,找不到(或不止一处)要插入的位置:" >&2
        echo "      $anchor" >&2
        echo "      先核对 scripts/singbox-overlay/$extra 该接在哪里,再改 scripts/build-singbox.sh。" >&2
        exit 1
    fi
    ANCHOR="$anchor" WHERE="$where" CODE="$code" awk '
        { sub(/\r$/, "") }
        $0 == ENVIRON["ANCHOR"] && ENVIRON["WHERE"] == "before" { print ENVIRON["CODE"] }
        { print }
        $0 == ENVIRON["ANCHOR"] && ENVIRON["WHERE"] == "after" { print ENVIRON["CODE"] }
    ' "$WORK_DIR/$upstream" > "$OVERLAY_DIR/$patched"
    tr -d '\r' < "$OVERLAY_SRC/$extra" > "$OVERLAY_DIR/extra_$(basename "$extra" .txt)"
    OVERLAY_ENTRIES="${OVERLAY_ENTRIES:+$OVERLAY_ENTRIES,}
  \"$upstream\": \"$OVERLAY_REL/$patched\",
  \"$target\": \"$OVERLAY_REL/extra_$(basename "$extra" .txt)\""
}

TAB="$(printf '\t')"
overlay_hook transport/wireguard/device_stack.go "${TAB}tunDevice.stack = ipStack" after \
    "${TAB}if err = limitInitialBuffers(ipStack); err != nil {
${TAB}${TAB}return nil, err
${TAB}}" transport_wireguard.go.txt transport/wireguard/litebox_buffers.go
overlay_hook route/conn.go "${TAB}if metadata.TLSFragment || metadata.TLSRecordFragment {" before \
    "${TAB}limitReceiveBuffer(metadata.InboundType, remoteConn)" route.go.txt route/litebox_buffers.go
printf '{"Replace": {%s\n}}\n' "$OVERLAY_ENTRIES" > "$OVERLAY_DIR/overlay.json"

mkdir -p "$OUTPUT_DIR"

for arch in amd64 arm64; do
    out="$OUTPUT_DIR/sing-box-linux-$arch"
    echo "构建 linux/$arch ..."
    (
        cd "$WORK_DIR"
        CGO_ENABLED=0 GOOS=linux GOARCH="$arch" GOTOOLCHAIN=local \
            go build -overlay "$OVERLAY_REL/overlay.json" -trimpath -tags "$BUILD_TAGS" -ldflags "$LDFLAGS" \
            -o "$OLDPWD/$out" ./cmd/sing-box
    )
    sha256sum "$out" | tee "$out.sha256"
done

# 用本机可执行的那份验证构建标签确实生效。
HOST_ARCH="$(uname -m)"
case "$HOST_ARCH" in
    x86_64) HOST_ARCH=amd64 ;;
    aarch64) HOST_ARCH=arm64 ;;
esac
if [ "$(uname -s)" = "Linux" ] && [ -x "$OUTPUT_DIR/sing-box-linux-$HOST_ARCH" ]; then
    echo
    echo "验证构建标签:"
    tags_line="$("$OUTPUT_DIR/sing-box-linux-$HOST_ARCH" version | grep '^Tags:')"
    echo "  $tags_line"
    for tag in with_v2ray_api with_wireguard with_gvisor; do
        if ! echo "$tags_line" | grep -q "$tag"; then
            echo "错误:构建标签中缺少 $tag" >&2
            exit 1
        fi
    done
fi

# 这个文件是排查"节点上跑的到底是哪一份"的起点,也是 litebox-install.sh
# 判断"已有的构建是不是当前固定的版本"的依据。
cat > "$OUTPUT_DIR/build-metadata.json" <<EOF
{
  "singbox_version": "${SINGBOX_VERSION}",
  "version_string": "${VERSION_STRING}",
  "build_tags": "${BUILD_TAGS}",
  "overlay_sha256": "$(cat "$OVERLAY_SRC"/*.go.txt | tr -d '\r' | sha256sum | cut -d' ' -f1)",
  "go_version": "$(GOTOOLCHAIN=local go env GOVERSION)",
  "revision": "$(git -C "$WORK_DIR" rev-parse HEAD)",
  "built_at": "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
}
EOF

echo
echo "完成,产物在 $OUTPUT_DIR:"
ls -la "$OUTPUT_DIR"
