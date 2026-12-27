# obuild — 不启动 Unity 编辑器、完全独立的 Unity 工程构建管线

`obuild` 直接读 Unity 工程源码：Roslyn 编译脚本 → 播放器模板装配 → **原生写出整套 SerializedFile v22 数据文件**（globalgamemanagers、level0..N、sharedassets0/1、resources.assets、unity_builtin_extra、boot.config），再从零烘焙资产（材质/贴图/prefab 展开/动画/Mesh/TMP 字体/AudioClip FSB5/TextAsset/LightingSettings/Shader），全程不启动 Unity 编辑器、不需要许可证、不需要 GPU 或显示环境。Go 静态单文件。

实测工程：`nana-smy/spaceflight-simulator-android`（Unity 2022.3.62，Mono，5 场景 / 1331 .cs / 60 托管插件 / 154 MB 资产）：构建 ~50 s，运行冒烟 20 s 跑满、0 引用失败、0 加载/音频错误。

## CI 状态

GitHub Actions 已在 `ubuntu-latest`（纯 CPU、无 GPU）上编译通过：见 `ci-status.txt`（当前：`obuild 0.4.2`，二进制 7,151,768 字节，sha256 `12ef8e24...745b`，go1.22.12）。

- `.github/workflows/ci.yml`：push / PR → 编译 + 自检 + 上传 artifact（`obuild-linux-x64`、`SHA256SUMS`）；打 `v*` tag 自动发 Release。
- 在任意 Unity 工程仓库里自动构建：复制 `examples/unity-project-workflow.yml` 到该仓库 `.github/workflows/obuild-ci.yml`，按需设置仓库变量 `OBUILD_RUNTIME_URL`（预裁剪运行时 tar.gz，可用 `ci/make-ci-runtime.sh` 从 Unity 编辑器生成）。

## 快速开始

```bash
# 1) 编译
go build -o obuild ./src        # 或下载 Release 里的 obuild-linux-x64
# 2) 准备最小运行时（263 MB，只含播放器模板/BCL/Roslyn/引用程序集/FSBTool）
./ci/prepare-runtime.sh ci-runtime          # 从 Unity 2022.3.62f3c1 中国版 Linux 编辑器裁剪
# 3) 构建工程
OBUILD_RUNTIME=$PWD/ci-runtime/Editor ./obuild build <unity-project> --out out
# 4) 冒烟运行（无 GPU）
cd out && DISPLAY= SDL_VIDEODRIVER=dummy timeout 25 "./<Product>.x86_64" -batchmode -nographics -logFile -
```

## 仓库结构

```
src/        Go 源码：SerializedFile 写入器、scene_*.go 资产烘焙、gpm_settings.go ProjectSettings 重生成、
            builtin_extra.go 自产 unity_builtin_extra、scene_audio.go FSB5 音频、seeds/ 内嵌 ggm 骨架、typetree_data.json
ci/         prepare-runtime.sh（下载编辑器→MD5→裁剪）、make-ci-runtime.sh（裁成最小运行时）
examples/   unity-project-workflow.yml（在 Unity 工程仓库里跑 GitHub Actions 的模板）
.github/    ci.yml：编译 + 自检 + artifact，打 tag v* 自动发 Release；bootstrap.yml：首次导入源码树（已完成）
```

## 实现要点

- SerializedFile v22 原生写入（类哈希类型表、无 TypeTree、平台 19、对齐/metadata 完整）。
- `globalgamemanagers`：内嵌骨架起步，按工程 `ProjectSettings/*.asset` 重新生成 PlayerSettings、InputManager、TagManager、AudioManager、GraphicsSettings、TimeManager、Physics/Physics2D、QualitySettings、NavMeshAreas、ClusterInputManager、VFXManager，改写场景表与 ResourceManager。
- 资产烘焙：.mat/TMP 材质、贴图、prefab 展开、.anim、Mesh、字体、TextAsset、.lighting、DLL 插件 MonoScript 指纹映射、子资产兜底映射。
- 音频：优先 FSBTool 编 FSB5 Vorbis；FSBTool 缺失或 `OBUILD_PURE_GO_AUDIO=1` 时走纯 Go（oggvorbis 解码 + 自写 FSB5 PCM16）。
- 自产 `unity_builtin_extra`（45 个内置 Shader 占位）与 `unity default resources`。

## 已知边界

- 0.5.0 起自定义 `.shader` 已用 `UnityShaderCompiler` 真实编译并写成原生 Shader(48)（GLCore 反射 + 变体）；真实 GPU 渲染未验证（本机无 GL/Vulkan 上下文）。
- 仅覆盖 Linux64 + Mono 播放器 + 内置渲染管线；IL2CPP、URP/HDRP 未实现。
- `globalgamemanagers` 中引擎自生成管理器（ScriptMapper/MonoManager/DelayedCallManager/RuntimeInitializeOnLoadManager/StreamingManager）保留骨架。
- `spaceflight-simulator-android` 远程 `main` 当前在 `Assets/Scripts/Assembly-CSharp/SFS/UI/DialogFitLayout.cs:136` 有 1 个编译错误（`RectTransform.rootCanvas` 不存在），需应用本地修复后才能端到端构建。

## 0.5.0：真实编译结果写入原生 Shader(48)

- 新增 `src/shader_lab.go`（ShaderLab 解析：Properties/Pass 状态继承/关键字组/压缩单行 shader 换行恢复/SubShader 级 `#pragma surface`）、`src/shader_build.go`（关键字变体、每个变体独立 `UnityShaderCompiler` 进程、程序条目 202012090 + 参数条目 `$Globals`/绑定、回填 `m_ParsedForm` 与 blob，`#pragma surface` 内置最小展开）、`src/shader_lz4.go`（纯 Go LZ4 block）、`src/shader_validate.go`（blob 解压/条目/引用自校验）。
- 结果：工程 44 个 `.shader` 全部真实编译（44/44，含 7 个单行压缩与 3 个曲面 shader）；完整 `obuild build` 77 s、退出码 0、回退占位 0；冒烟 15 s 跑满、`[Hub]` 2 次。
- CI 最小运行时需新增 `Data/Tools/UnityShaderCompiler`、`libdxcompiler.so`、`D3DCompiler_47.dll`、`Data/CGIncludes`（`ci/make-ci-runtime.sh` 已包含）；`OBUILD_SHADER_STUB=1` 可强制旧占位路径。

## 0.4.3：原生接入 UnityShaderCompiler（不启动编辑器也能真实编译 Shader）

`obuild shaderprobe <file.shader> --runtime DIR [--platform 15|18] [--sout FILE]` 用 Go 直接实现 Unity 编辑器侧的本地 IPC 协议（`src/shader_ipc.go`），拉起 `Data/Tools/UnityShaderCompiler` 并完成 `initializeCompiler` → `compileSnippet` → `shutdown`，把 `.shader` 里的 CGPROGRAM/HLSLPROGRAM 程序块真编译成播放器可用的程序字节。

- 线格式：每条数据项前 4 字节标记 `e4 d1 0b 0c`，整数 i32 LE、长度/长整数 u64 LE、字符串=len+bytes；握手为空串；`initializeCompiler` 后回协议号与能力表（2022.3.62f3c1：协议 `0xfc04c230`，能力表 26 项）。
- 2022.3 的 `compileSnippet` 请求在 `disabled` 列表后只有 `keywords_off`（i32），随后是 `flags(u64) language program platform requirements(u64) program_mask start_line toolchain`；较新的 6000.x 在两者之间多一个 `constants` 字符串（提前插入会让编译器报 `Protocol error - failed to match magic number`）。
- 运行时需要随编辑器分发的 `Data/Tools/libdxcompiler.so` 与 `Data/Tools/D3DCompiler_47.dll`（裁剪运行时需保留）；CGIncludes 在 `Data/CGIncludes`。
- `#pragma vertex/fragment` 决定 `program_mask`（vertex=2，fragment=4）；CGPROGRAM 的 `language=0`，HLSLPROGRAM 的 `language=3`。
- 实测（spaceflight-simulator-android，44 个 `.shader`，首块、platform 15 GLCore）：32 个成功产出 GLSL 程序（`program_type=6`，含反射行），如 `Hidden/FillCrop` 2116 字节、`SFS/Atmosphere` 8115 字节、`TMP_SDF` 8595 字节；platform 18 Vulkan 也可编译（`Hidden/FillCrop` 1161 字节）。失败 12 个：5 个 `#pragma surface` 曲面着色器、其余为解包成单行且 pragma 粘连或 CGINCLUDE 结构。
- 0.4.3 时真实编译结果尚未写入对象；0.5.0 已完成接入。
