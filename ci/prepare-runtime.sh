#!/usr/bin/env bash
# prepare-runtime.sh — CI 用：下载 Unity 2022.3.62f3c1 中国版 Linux 编辑器 → 校验 MD5 → 解压 → 生成最小 obuild 运行时
# 用法: prepare-runtime.sh <输出目录>   （环境变量 UNITY_URL / UNITY_MD5 可覆盖）
set -euo pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
OUT="${1:?用法: prepare-runtime.sh <输出目录>}"
UNITY_URL="${UNITY_URL:-https://download.unitychina.cn/download_unity/1623fc0bbb97/LinuxEditorInstaller/Unity-2022.3.62f3c1.tar.xz}"
UNITY_MD5="${UNITY_MD5:-454ba0f5b172e77d132fce9fe509bef4}"
TARBALL="${UNITY_TARBALL:-/tmp/$(basename "$UNITY_URL")}"
if [ ! -f "$TARBALL" ]; then
  echo "[1/4] 下载 $UNITY_URL"
  curl -fSL --retry 5 --retry-delay 5 -o "$TARBALL.part" "$UNITY_URL"
  mv "$TARBALL.part" "$TARBALL"
fi
echo "[2/4] 校验 MD5"
echo "$UNITY_MD5  $TARBALL" | md5sum -c -
echo "[3/4] 解压（只需 Data 内几个目录，全量解压到 /tmp 后裁剪）"
XDIR="$(mktemp -d /tmp/unity-editor.XXXXXX)"
tar -xJf "$TARBALL" -C "$XDIR"
ED="$(find "$XDIR" -maxdepth 3 -type d -name Data | head -1)"
[ -n "$ED" ] || { echo "错误: 解压后找不到 Data 目录" >&2; exit 1; }
echo "[4/4] 裁剪最小运行时 → $OUT"
bash "$HERE/make-ci-runtime.sh" "$(dirname "$ED")" "$OUT"
rm -rf "$XDIR"
