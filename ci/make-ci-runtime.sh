#!/usr/bin/env bash
# make-ci-runtime.sh — 从完整/裁剪 Unity 编辑器目录（含 Data/）生成 obuild 的最小 CI 运行时（约 260 MB，纯 CPU，无 GPU/显示依赖）
# 用法: make-ci-runtime.sh <Unity编辑器目录(含Data)> <输出目录，最终得到 <输出目录>/Editor/Data>
set -euo pipefail
SRC="${1:?用法: make-ci-runtime.sh <Unity Editor 目录> <输出目录>}"
OUT="${2:?用法: make-ci-runtime.sh <Unity Editor 目录> <输出目录>}"
# 允许传入 Editor 目录或它的 Data 目录
[ -d "$SRC/Data" ] && DATA="$SRC/Data" || DATA="$SRC"
[ -d "$DATA/PlaybackEngines" ] || { echo "错误: $DATA 不是 Unity 编辑器 Data 目录" >&2; exit 1; }
DST="$OUT/Editor/Data"
rm -rf "$OUT/Editor"; mkdir -p "$DST/PlaybackEngines/LinuxStandaloneSupport/Variations" "$DST/MonoBleedingEdge/lib/mono" "$DST/Tools" "$DST/Managed"
echo "[1/3] 复制 obuild 需要的构建模块"
cp -a "$DATA/PlaybackEngines/LinuxStandaloneSupport/Variations/linux64_player_nondevelopment_mono" "$DST/PlaybackEngines/LinuxStandaloneSupport/Variations/"
cp -a "$DATA/MonoBleedingEdge/lib/mono/unityjit-linux" "$DST/MonoBleedingEdge/lib/mono/"
cp -a "$DATA/DotNetSdkRoslyn" "$DATA/NetCoreRuntime" "$DATA/UnityReferenceAssemblies" "$DATA/NetStandard" "$DST/"
cp -a "$DATA/Managed/UnityEngine" "$DST/Managed/"
for f in UnityEngine.dll UnityEditor.dll Newtonsoft.Json.dll; do [ -f "$DATA/Managed/$f" ] && cp -a "$DATA/Managed/$f" "$DST/Managed/"; done
cp -a "$DATA/Tools/FSBTool" "$DST/Tools/" 2>/dev/null || true   # FSBTool 可选（缺失时 obuild 自动走纯 Go PCM16 音频）
# 着色器真实编译：UnityShaderCompiler 及其依赖（纯 CPU），以及 CGIncludes
for f in UnityShaderCompiler libdxcompiler.so D3DCompiler_47.dll; do
  [ -f "$DATA/Tools/$f" ] && cp -a "$DATA/Tools/$f" "$DST/Tools/"
done
[ -d "$DATA/CGIncludes" ] && cp -a "$DATA/CGIncludes" "$DST/CGIncludes"
echo "[2/3] 去除调试符号与文档"
find "$OUT" \( -name "*.pdb" -o -name "*_s.debug" -o -name "*.xml" -o -name "*.mdb" \) -type f -delete 2>/dev/null || true
echo "[3/3] 清单"
{ echo "unity_version=${UNITY_VERSION:-unknown}"; echo "created=$(date -u +%FT%TZ)"; du -sh "$OUT/Editor"; find "$OUT/Editor" -type f | wc -l; } > "$OUT/runtime-manifest.txt"
cat "$OUT/runtime-manifest.txt"
