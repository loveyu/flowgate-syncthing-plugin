#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
UPSTREAM_DIR="$SCRIPT_DIR/upstream/syncthing"
PLUGIN_SRC_DIR="$SCRIPT_DIR/plugin"
STAGING_PKG_DIR="$UPSTREAM_DIR/cmd/flowgate_plugin"
OUT_DIR="${OUT_DIR:-$SCRIPT_DIR/dist}"
ABIS="${SYNCTHING_PLUGIN_ABIS:-arm64-v8a}"
RUN_TESTS=0

for arg in "$@"; do
  case "$arg" in
    --test) RUN_TESTS=1 ;;
    *) OUT_DIR="$arg" ;;
  esac
done

if [[ ! -f "$UPSTREAM_DIR/go.mod" ]]; then
  echo "未找到 upstream/syncthing 子模块，请先执行: git submodule update --init --depth 1" >&2
  exit 1
fi

cleanup() {
  rm -rf "$STAGING_PKG_DIR"
}
trap cleanup EXIT

rm -rf "$STAGING_PKG_DIR"
mkdir -p "$STAGING_PKG_DIR"
cp "$PLUGIN_SRC_DIR"/*.go "$STAGING_PKG_DIR/"

cd "$UPSTREAM_DIR"

SYNCTHING_VERSION="$(git describe --tags --always 2>/dev/null || echo 'v2.2.0')"
BUILD_STAMP="$(git show -s --format=%ct HEAD 2>/dev/null || date +%s)"

echo "=== Generating Syncthing GUI assets ($SYNCTHING_VERSION) ==="
go run build.go assets

if [[ "$RUN_TESTS" -eq 1 ]]; then
  echo "=== Running host Go unit tests ==="
  go test -v -ldflags="-checklinkname=0" ./cmd/flowgate_plugin/...
fi

# 探测 Android NDK 路径
NDK_DIR="${ANDROID_NDK_HOME:-${FLOWGATE_ANDROID_NDK_DIR:-}}"
if [[ -z "$NDK_DIR" ]]; then
  DEFAULT_NDK="$SCRIPT_DIR/../message_forwarders_center_android/app/build/tools/android-ndk/r27c"
  if [[ -d "$DEFAULT_NDK" ]]; then
    NDK_DIR="$DEFAULT_NDK"
  fi
fi

NDK_BIN="$NDK_DIR/toolchains/llvm/prebuilt/linux-x86_64/bin"
if [[ -z "$NDK_DIR" || ! -x "$NDK_BIN/aarch64-linux-android33-clang" ]]; then
  echo "未找到 Android NDK (r27c+): $NDK_BIN" >&2
  echo "请设置 ANDROID_NDK_HOME 或 FLOWGATE_ANDROID_NDK_DIR" >&2
  exit 1
fi

LDFLAGS="-s -w -buildid= -checklinkname=0"
LDFLAGS="$LDFLAGS -X github.com/syncthing/syncthing/lib/build.Version=${SYNCTHING_VERSION}"
LDFLAGS="$LDFLAGS -X github.com/syncthing/syncthing/lib/build.Stamp=${BUILD_STAMP}"
LDFLAGS="$LDFLAGS -X github.com/syncthing/syncthing/lib/build.User=flowgate"
LDFLAGS="$LDFLAGS -X github.com/syncthing/syncthing/lib/build.Host=android-plugin"
LDFLAGS="$LDFLAGS -X github.com/syncthing/syncthing/lib/build.Tags=noupgrade,FlowGate"

for abi in $ABIS; do
  case "$abi" in
    arm64-v8a)
      GOARCH=arm64
      CC="$NDK_BIN/aarch64-linux-android33-clang"
      ;;
    x86_64)
      GOARCH=amd64
      CC="$NDK_BIN/x86_64-linux-android33-clang"
      ;;
    *)
      echo "不支持的 ABI: $abi" >&2
      exit 1
      ;;
  esac

  mkdir -p "$OUT_DIR/$abi"
  SO_PATH="$OUT_DIR/$abi/libsyncthing_plugin.so"
  echo "=== Building libsyncthing_plugin.so ($SYNCTHING_VERSION) for $abi ==="
  CGO_ENABLED=1 \
  GOOS=android \
  GOARCH="$GOARCH" \
  CC="$CC" \
  CGO_LDFLAGS="-Wl,-z,max-page-size=16384" \
  go build \
    -tags noupgrade \
    -trimpath \
    -buildvcs=false \
    -ldflags="$LDFLAGS" \
    -buildmode=c-shared \
    -o "$SO_PATH" \
    ./cmd/flowgate_plugin

  rm -f "$OUT_DIR/$abi/libsyncthing_plugin.h"

  echo "=== Verifying JNI symbols ($abi) ==="
  SYMBOLS="$("$NDK_BIN/llvm-nm" -D "$SO_PATH")"
  for sym in \
    Java_info_loveyu_mfca_plugin_SyncthingPluginCore_nativeGetVersion \
    Java_info_loveyu_mfca_plugin_SyncthingPluginCore_nativeStart \
    Java_info_loveyu_mfca_plugin_SyncthingPluginCore_nativeStop \
    Java_info_loveyu_mfca_plugin_SyncthingPluginCore_nativeIsRunning \
    Java_info_loveyu_mfca_plugin_SyncthingPluginCore_nativeGetDeviceId \
    Java_info_loveyu_mfca_plugin_SyncthingPluginCore_nativeGetLastError; do
    if ! grep -q "$sym" <<< "$SYMBOLS"; then
      echo "缺少 JNI 导出符号: $sym" >&2
      exit 1
    fi
  done

  gzip -kf -9 "$SO_PATH"
  ls -lh "$SO_PATH" "$SO_PATH.gz"
done
