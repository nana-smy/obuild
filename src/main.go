// obuild — 不启动 Unity 编辑器的开放构建管线（MVP）
//
// 子命令：
//   version
//   doctor   [--runtime DIR]
//   scan     <project> [--json]
//   compile  <project> --out DIR [--runtime DIR] [--target linux64|android] [--editor] [--defines A;B] [--verbose]
//   assemble <project> --out DIR [--runtime DIR] [--compiled DIR]
//   build    <project> --out DIR [--runtime DIR] [--editor] [--defines A;B] [--run] [--verbose]
//
// 管线阶段：scan（解析工程）→ compile（Roslyn 编译脚本）→ assemble（模板装配播放器目录）
//           → playerdata（Unity 序列化数据：未实现，见 README 边界说明）
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const obuildVersion = "0.5.0"

var (
	flagRuntime  string
	flagOut      string
	flagCompiled string
	flagTarget   = "linux64"
	flagEditor   bool
	flagDefines  string
	flagJSON     bool
	flagRun      bool
	flagVerbose  bool
	flagTimeout  = 30
	flagUnityVer = "2022.3.62"
	flagPDTempl  string
)

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		usage()
		os.Exit(1)
	}
	cmd := args[0]
	rest := args[1:]
	if err := parseFlags(rest); err != nil {
		fatalf("%v", err)
	}
	var err error
	switch cmd {
	case "version", "-v", "--version":
		fmt.Printf("obuild %s (open build pipeline MVP)\n", obuildVersion)
	case "help", "-h", "--help":
		usage()
	case "doctor":
		err = cmdDoctor()
	case "scan":
		err = cmdScan()
	case "compile":
		err = cmdCompile()
	case "assemble":
		err = cmdAssemble()
	case "build":
		err = cmdBuild()
	case "shaderprobe":
		err = cmdShaderProbe(positional)
	default:
		err = fmt.Errorf("未知子命令 %q", cmd)
	}
	if err != nil {
		var ce *compileError
		if errors.As(err, &ce) {
			fmt.Fprintf(os.Stderr, "obuild: 脚本编译失败：%s\n", ce.msg)
			os.Exit(3)
		}
		fmt.Fprintf(os.Stderr, "obuild: %v\n", err)
		os.Exit(4)
	}
}

func usage() {
	fmt.Print(`obuild — 不启动 Unity 编辑器的开放构建管线（MVP）

用法:
  obuild version
  obuild doctor   [--runtime DIR]
  obuild scan     <project> [--json]
  obuild compile  <project> --out DIR [--runtime DIR] [--target linux64] [--editor] [--defines A;B] [--verbose]
  obuild assemble <project> --out DIR [--runtime DIR] [--compiled DIR]
  obuild build    <project> --out DIR [--runtime DIR] [--editor] [--defines A;B] [--run] [--verbose]
  obuild shaderprobe <file.shader> [--runtime DIR] [--platform 15|18] [--language 0|1] [--mask N] [--sout FILE]

选项:
  --runtime DIR    裁剪后的 Unity 运行时目录（含 Data/），或直接指向 Data 目录
  --out DIR        输出目录
  --compiled DIR   已编译产物目录（默认 <out>/compiled）
  --target NAME    linux64（默认，唯一有播放器模板的目标）| android（仅做符号/引用分析）
  --editor         额外编译 Editor 程序集（Assembly-CSharp-Editor.dll）
  --defines LIST   追加分号分隔的编译符号
  --json           scan 输出 JSON
  --run            装配完成后尝试启动播放器并记录其真实输出
  --timeout SEC    --run 的超时秒数（默认 30）
  --verbose        打印编译器与装配细节
`)
}

// parseFlags 支持“选项出现在任意位置”，未知参数收集到位置参数。
func parseFlags(args []string) error {
	for i := 0; i < len(args); i++ {
		a := args[i]
		next := func() (string, error) {
			if i+1 >= len(args) {
				return "", fmt.Errorf("选项 %s 缺少参数", a)
			}
			i++
			return args[i], nil
		}
		var err error
		switch {
		case a == "--runtime":
			flagRuntime, err = next()
		case strings.HasPrefix(a, "--runtime="):
			flagRuntime = strings.TrimPrefix(a, "--runtime=")
		case a == "--out" || a == "-o":
			flagOut, err = next()
		case strings.HasPrefix(a, "--out="):
			flagOut = strings.TrimPrefix(a, "--out=")
		case a == "--compiled":
			flagCompiled, err = next()
		case a == "--target":
			flagTarget, err = next()
		case strings.HasPrefix(a, "--target="):
			flagTarget = strings.TrimPrefix(a, "--target=")
		case a == "--editor":
			flagEditor = true
		case a == "--defines":
			flagDefines, err = next()
		case strings.HasPrefix(a, "--defines="):
			flagDefines = strings.TrimPrefix(a, "--defines=")
		case a == "--json":
			flagJSON = true
		case a == "--run":
			flagRun = true
		case a == "--playerdata-template":
			flagPDTempl, err = next()
		case strings.HasPrefix(a, "--playerdata-template="):
			flagPDTempl = strings.TrimPrefix(a, "--playerdata-template=")
		case a == "--verbose":
			flagVerbose = true
		case a == "--timeout":
			var s string
			s, err = next()
			if err == nil {
				flagTimeout, err = strconv.Atoi(s)
			}
		case a == "--unity-version":
			flagUnityVer, err = next()
		case a == "--platform":
			var s string
			s, err = next()
			if err == nil {
				flagShaderPlatform, err = strconv.Atoi(s)
			}
		case a == "--language":
			var s string
			s, err = next()
			if err == nil {
				flagShaderLang, err = strconv.Atoi(s)
			}
		case a == "--mask":
			var s string
			s, err = next()
			if err == nil {
				flagShaderMask, err = strconv.Atoi(s)
				if err == nil {
					flagShaderMaskSet = true
				}
			}
		case a == "--program":
			var s string
			s, err = next()
			if err == nil {
				flagShaderProgram, err = strconv.Atoi(s)
			}
		case a == "--sout":
			flagShaderOut, err = next()
		case strings.HasPrefix(a, "-"):
			if a == "-h" {
				continue
			}
			return fmt.Errorf("未知选项 %s", a)
		default:
			positional = append(positional, a)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

var positional []string

func fatalf(format string, a ...any) { fmt.Fprintf(os.Stderr, "obuild: "+format+"\n", a...); os.Exit(4) }

type compileError struct{ msg string }

func (e *compileError) Error() string { return e.msg }

// ---------------------------------------------------------------- runtime

type runtimeInfo struct {
	Root      string // 含 Data/ 的编辑器根
	Data      string // .../Data
	VerMajor  int
	VerMinor  int
	VerPatch  int
	VerString string
	VerFull   string // 含后缀的完整版本串（如 2022.3.62f3c1），SerializedFile 头里必须与引擎完全一致
	VerDefs   []string
}

func findRuntime() (*runtimeInfo, error) {
	cands := []string{}
	if flagRuntime != "" {
		cands = append(cands, flagRuntime)
	}
	if v := os.Getenv("OBUILD_RUNTIME"); v != "" {
		cands = append(cands, v)
	}
	if exe, err := os.Executable(); err == nil {
		d := filepath.Dir(exe)
		cands = append(cands, filepath.Join(d, "runtime", "Editor"), filepath.Join(d, "..", "ubuild", "runtime", "Editor"))
	}
	if wd, err := os.Getwd(); err == nil {
		cands = append(cands, filepath.Join(wd, "runtime", "Editor"), filepath.Join(wd, "..", "ubuild", "runtime", "Editor"), filepath.Join(wd, "ubuild", "runtime", "Editor"))
	}
	for _, c := range cands {
		abs, _ := filepath.Abs(c)
		root := abs
		if filepath.Base(abs) == "Data" {
			root = filepath.Dir(abs)
		}
		data := filepath.Join(root, "Data")
		if st, err := os.Stat(filepath.Join(data, "Managed")); err == nil && st.IsDir() {
			return makeRuntime(root, data), nil
		}
		if st, err := os.Stat(filepath.Join(root, "Managed")); err == nil && st.IsDir() && filepath.Base(abs) == "Data" {
			return makeRuntime(root, abs), nil
		}
	}
	return nil, fmt.Errorf("找不到裁剪后的 Unity 运行时（试过 %d 个候选），请用 --runtime 指定（含 Data/ 的目录）", len(cands))
}

var verRe = regexp.MustCompile(`(\d{4})\.(\d+)\.(\d+)`)

func makeRuntime(root, data string) *runtimeInfo {
	r := &runtimeInfo{Root: root, Data: data, VerMajor: 2022, VerMinor: 3, VerPatch: 62}
	if m := verRe.FindStringSubmatch(root); m != nil {
		r.VerMajor, _ = strconv.Atoi(m[1])
		r.VerMinor, _ = strconv.Atoi(m[2])
		r.VerPatch, _ = strconv.Atoi(m[3])
	} else if m := verRe.FindStringSubmatch(flagUnityVer); m != nil {
		r.VerMajor, _ = strconv.Atoi(m[1])
		r.VerMinor, _ = strconv.Atoi(m[2])
		r.VerPatch, _ = strconv.Atoi(m[3])
	}
	r.VerString = fmt.Sprintf("%d.%d.%d", r.VerMajor, r.VerMinor, r.VerPatch)
	r.VerFull = detectFullVersion(data, r.VerString)
	r.VerDefs = versionDefines(r.VerMajor, r.VerMinor, r.VerPatch)
	return r
}

// detectFullVersion：从播放器模板的 UnityPlayer.so 里取完整版本串（带 f3c1 之类后缀），取不到则回退到 x.y.z
func detectFullVersion(data, base string) string {
	so := filepath.Join(data, "PlaybackEngines", "LinuxStandaloneSupport", "Variations", "linux64_player_nondevelopment_mono", "UnityPlayer.so")
	b, err := os.ReadFile(so)
	if err != nil {
		return base
	}
	re := regexp.MustCompile(regexp.QuoteMeta(base) + `[abfp][0-9]+[a-zA-Z0-9]*`)
	if m := re.Find(b); m != nil {
		return string(m)
	}
	return base
}

func versionDefines(maj, min, patch int) []string {
	defs := []string{
		fmt.Sprintf("UNITY_%d_%d_%d", maj, min, patch),
		fmt.Sprintf("UNITY_%d_%d", maj, min),
		fmt.Sprintf("UNITY_%d", maj),
	}
	// UNITY_5_3_OR_NEWER ... UNITY_<maj>_<min>_OR_NEWER 连续链
	base := [][2]int{{5, 3}, {5, 4}, {5, 5}, {5, 6}}
	for y := 2017; y <= maj; y++ {
		base = append(base, [2]int{y, 1}, [2]int{y, 2}, [2]int{y, 3}, [2]int{y, 4})
	}
	for _, b := range base {
		if b[0] < maj || (b[0] == maj && b[1] <= min) {
			defs = append(defs, fmt.Sprintf("UNITY_%d_%d_OR_NEWER", b[0], b[1]))
		}
	}
	return defs
}

func (r *runtimeInfo) linux64Template() string {
	return filepath.Join(r.Data, "PlaybackEngines", "LinuxStandaloneSupport", "Variations", "linux64_player_nondevelopment_mono")
}

func cmdDoctor() error {
	r, err := findRuntime()
	if err != nil {
		return err
	}
	fmt.Printf("obuild %s doctor\nruntime root : %s\nunity version: %s\n", obuildVersion, r.Root, r.VerString)
	checks := []struct {
		name string
		path string
		dir  bool
	}{
		{"Roslyn 编译器 (csc.dll)", filepath.Join(r.Data, "DotNetSdkRoslyn", "csc.dll"), false},
		{"NetCore 运行时 (dotnet)", filepath.Join(r.Data, "NetCoreRuntime", "dotnet"), false},
		{"引擎引用程序集目录", filepath.Join(r.Data, "Managed", "UnityEngine"), true},
		{"编辑器程序集目录", filepath.Join(r.Data, "Managed"), true},
		{".NET Standard 2.1 参考程序集", filepath.Join(r.Data, "NetStandard", "ref", "2.1.0", "netstandard.dll"), false},
		{".NET Standard 兼容 shim", filepath.Join(r.Data, "NetStandard", "compat", "2.1.0", "shims", "netfx"), true},
		{"Mono BCL (unityjit-linux)", filepath.Join(r.Data, "MonoBleedingEdge", "lib", "mono", "unityjit-linux"), true},
		{"Linux64 播放器模板", r.linux64Template(), true},
		{"播放器模板 UnityPlayer.so", filepath.Join(r.linux64Template(), "UnityPlayer.so"), false},
		{"播放器模板 Data/Managed", filepath.Join(r.linux64Template(), "Data", "Managed"), true},
		{"播放器模板 Data/MonoBleedingEdge", filepath.Join(r.linux64Template(), "Data", "MonoBleedingEdge"), true},
	}
	fail := 0
	for _, c := range checks {
		st, err := os.Stat(c.path)
		ok := err == nil && (st.IsDir() == c.dir)
		mark := "OK  "
		if !ok {
			mark = "MISS"
			fail++
		}
		fmt.Printf("  [%s] %s\n", mark, c.name)
	}
	// 播放器数据缺口（如实展示）
	gap := []string{"globalgamemanagers", "globalgamemanagers.assets", "level0", "sharedassets0.assets", "boot.config"}
	for _, g := range gap {
		if _, err := os.Stat(filepath.Join(r.linux64Template(), "Data", g)); err != nil {
			fmt.Printf("  [GAP ] 模板不含 %s（Unity 编辑器构建期由原生代码生成）\n", g)
		}
	}
	if fail > 0 {
		return fmt.Errorf("有 %d 项必需组件缺失", fail)
	}
	fmt.Println("结论: 脚本编译 + 播放器装配所需组件齐全；playerdata 阶段见 README §边界。")
	return nil
}

// ---------------------------------------------------------------- scan

type projectInfo struct {
	Root           string         `json:"root"`
	UnityVersion   string         `json:"unity_version"`
	ProductName    string         `json:"product_name"`
	CompanyName    string         `json:"company_name"`
	BundleVersion  string         `json:"bundle_version"`
	ScriptDefines  []string       `json:"script_defines"`
	Scenes         []string       `json:"scenes"`
	SceneStats     []sceneStat    `json:"scene_stats"`
	AssetCounts    map[string]int `json:"asset_counts"`
	TotalAssets    int            `json:"total_assets"`
	TotalBytes     int64          `json:"total_bytes"`
	ScriptTotal    int            `json:"script_total"`
	ScriptPlayer   int            `json:"script_player"`
	ScriptEditor   int            `json:"script_editor"`
	PrecompiledDLL int            `json:"precompiled_dlls_managed"`
	NativeDLL      int            `json:"native_dlls"`
	NoAsmdef       bool           `json:"assembly_split_none"`
	Packages       []string       `json:"packages"`
	ShaderFiles    int            `json:"shader_files"`
	Prefabs        int            `json:"prefabs"`
}

type sceneStat struct {
	Path       string `json:"path"`
	Bytes      int64  `json:"bytes"`
	GameObjects int   `json:"game_objects"`
	MonoBehaviours int `json:"mono_behaviours"`
	Transforms int    `json:"transforms"`
}

var platformSkipDirs = map[string]bool{
	"Editor": true, "Android": true, "iOS": true, "tvOS": true, "Windows": true, "Win": true,
	"Win32": true, "Win64": true, "OSX": true, "macOS": true, "WSA": true, "UWP": true,
}

func splitRel(rel string) []string { return strings.Split(filepath.ToSlash(rel), "/") }

func isEditorPath(rel string) bool {
	for _, p := range splitRel(rel) {
		if p == "Editor" {
			return true
		}
	}
	return false
}

func isPlatformSkipped(rel string) bool {
	parts := splitRel(rel)
	for _, p := range parts[:len(parts)-1] {
		if platformSkipDirs[p] && p != "Editor" {
			return true
		}
	}
	return false
}

func isManagedDLL(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	// CLI 元数据签名 "BSJB" 在 PE 文件里，读头部 2 MB 足够覆盖大多数程序集
	buf := make([]byte, 2<<20)
	n, _ := io.ReadFull(f, buf)
	return bytes.Contains(buf[:n], []byte("BSJB"))
}

func scanProject(root string) (*projectInfo, error) {
	st, err := os.Stat(root)
	if err != nil || !st.IsDir() {
		return nil, fmt.Errorf("工程目录不存在: %s", root)
	}
	if _, err := os.Stat(filepath.Join(root, "Assets")); err != nil {
		return nil, fmt.Errorf("%s 下没有 Assets/，不像 Unity 工程", root)
	}
	p := &projectInfo{Root: root, AssetCounts: map[string]int{}}
	// ProjectVersion
	if b, err := os.ReadFile(filepath.Join(root, "ProjectSettings", "ProjectVersion.txt")); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(l, "m_EditorVersion:") {
				p.UnityVersion = strings.TrimSpace(strings.TrimPrefix(l, "m_EditorVersion:"))
			}
		}
	}
	// ProjectSettings.asset
	if b, err := os.ReadFile(filepath.Join(root, "ProjectSettings", "ProjectSettings.asset")); err == nil {
		txt := string(b)
		p.ProductName = yamlScalar(txt, "productName")
		p.CompanyName = yamlScalar(txt, "companyName")
		p.BundleVersion = yamlScalar(txt, "bundleVersion")
		p.ScriptDefines = parseScriptingDefines(txt)
	}
	// EditorBuildSettings scenes
	if b, err := os.ReadFile(filepath.Join(root, "ProjectSettings", "EditorBuildSettings.asset")); err == nil {
		re := regexp.MustCompile(`(?m)^\s*-\s*enabled:\s*(\d+)\s*\n\s*path:\s*(.+?)\s*$`)
		for _, m := range re.FindAllStringSubmatch(string(b), -1) {
			if m[1] != "0" {
				p.Scenes = append(p.Scenes, strings.TrimSpace(m[2]))
			}
		}
	}
	// Packages/manifest.json
	if b, err := os.ReadFile(filepath.Join(root, "Packages", "manifest.json")); err == nil {
		var mf struct {
			Dependencies map[string]string `json:"dependencies"`
		}
		if json.Unmarshal(b, &mf) == nil {
			for k := range mf.Dependencies {
				p.Packages = append(p.Packages, k)
			}
			sort.Strings(p.Packages)
		}
	}
	asmdefCount := 0
	assetsDir := filepath.Join(root, "Assets")
	err = filepath.WalkDir(assetsDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && path != assetsDir {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(assetsDir, path)
		ext := strings.ToLower(filepath.Ext(path))
		fi, _ := d.Info()
		if fi != nil {
			p.TotalBytes += fi.Size()
			p.AssetCounts[ext]++
			p.TotalAssets++
		}
		switch ext {
		case ".cs":
			p.ScriptTotal++
			if isEditorPath(rel) {
				p.ScriptEditor++
			} else {
				p.ScriptPlayer++
			}
		case ".dll":
			if isManagedDLL(path) {
				p.PrecompiledDLL++
			} else {
				p.NativeDLL++
			}
		case ".asmdef":
			asmdefCount++
		case ".shader", ".shadergraph", ".cginc", ".hlsl":
			p.ShaderFiles++
		case ".prefab":
			p.Prefabs++
		case ".unity":
			ss := sceneStat{Path: filepath.ToSlash(rel)}
			if fi != nil {
				ss.Bytes = fi.Size()
			}
			if b, err := os.ReadFile(path); err == nil && fi != nil && fi.Size() < 64<<20 {
				ss.GameObjects = bytes.Count(b, []byte("\n--- !u!1 &"))
				ss.MonoBehaviours = bytes.Count(b, []byte("\n--- !u!114 &"))
				ss.Transforms = bytes.Count(b, []byte("\n--- !u!224 &")) + bytes.Count(b, []byte("\n--- !u!4 &"))
			}
			p.SceneStats = append(p.SceneStats, ss)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	p.NoAsmdef = asmdefCount == 0
	sort.Slice(p.SceneStats, func(i, j int) bool { return p.SceneStats[i].Path < p.SceneStats[j].Path })
	return p, nil
}

func yamlScalar(txt, key string) string {
	re := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(key) + `:\s*(.+?)\s*$`)
	if m := re.FindStringSubmatch(txt); m != nil {
		return strings.Trim(strings.TrimSpace(m[1]), `"'`)
	}
	return ""
}

func parseScriptingDefines(txt string) []string {
	lines := strings.Split(txt, "\n")
	in := false
	var out []string
	seen := map[string]bool{}
	for _, l := range lines {
		if strings.HasPrefix(l, "  scriptingDefineSymbols:") {
			in = true
			continue
		}
		if in {
			if l != "" && !strings.HasPrefix(l, "   ") {
				break
			}
			t := strings.TrimSpace(l)
			idx := strings.Index(t, ":")
			if idx < 0 {
				continue
			}
			k := strings.TrimSpace(t[:idx])
			v := strings.TrimSpace(t[idx+1:])
			if v == "" {
				continue
			}
			if k == "Standalone" || k == "1" || strings.HasPrefix(k, "Standalone") {
				for _, d := range strings.Split(v, ";") {
					d = strings.TrimSpace(d)
					if d != "" && !seen[d] {
						seen[d] = true
						out = append(out, d)
					}
				}
			}
		}
	}
	return out
}

func cmdScan() error {
	if len(positional) < 1 {
		return errors.New("用法: obuild scan <project> [--json]")
	}
	p, err := scanProject(positional[0])
	if err != nil {
		return err
	}
	if flagJSON {
		b, _ := json.MarshalIndent(p, "", "  ")
		fmt.Println(string(b))
		return nil
	}
	fmt.Printf("obuild scan %s\n", p.Root)
	fmt.Printf("  Unity 版本      : %s（工程声明）\n", p.UnityVersion)
	fmt.Printf("  产品            : %s / %s / v%s\n", p.CompanyName, p.ProductName, p.BundleVersion)
	fmt.Printf("  资源总数        : %d 个文件, %.1f MB\n", p.TotalAssets, float64(p.TotalBytes)/1e6)
	fmt.Printf("  脚本            : %d 个（玩家 %d，Editor %d）, asmdef: %v\n", p.ScriptTotal, p.ScriptPlayer, p.ScriptEditor, !p.NoAsmdef)
	fmt.Printf("  预编译 DLL      : 托管 %d, 原生 %d\n", p.PrecompiledDLL, p.NativeDLL)
	fmt.Printf("  着色器文件      : %d, 预制体: %d\n", p.ShaderFiles, p.Prefabs)
	fmt.Printf("  包依赖          : %d 个（manifest.json）\n", len(p.Packages))
	if len(p.ScriptDefines) > 0 {
		fmt.Printf("  工程自定义符号  : %s\n", strings.Join(p.ScriptDefines, ";"))
	}
	fmt.Printf("  构建场景        : %d 个\n", len(p.Scenes))
	for _, sc := range p.SceneStats {
		fmt.Printf("    - %-42s %7.1f KB  GO=%-5d Transform=%-5d MonoBehaviour=%d\n", sc.Path, float64(sc.Bytes)/1024, sc.GameObjects, sc.Transforms, sc.MonoBehaviours)
	}
	keys := []string{}
	for k := range p.AssetCounts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return p.AssetCounts[keys[i]] > p.AssetCounts[keys[j]] })
	top := keys
	if len(top) > 10 {
		top = top[:10]
	}
	parts := []string{}
	for _, k := range top {
		parts = append(parts, fmt.Sprintf("%s=%d", k, p.AssetCounts[k]))
	}
	fmt.Printf("  资源分布(前10)  : %s\n", strings.Join(parts, " "))
	return nil
}

// ---------------------------------------------------------------- compile

func definesFor(r *runtimeInfo, editor bool, extra []string) []string {
	var d []string
	d = append(d, r.VerDefs...)
	switch flagTarget {
	case "linux64":
		d = append(d, "UNITY_STANDALONE_LINUX", "UNITY_STANDALONE", "PLATFORM_STANDALONE_LINUX", "PLATFORM_STANDALONE", "UNITY_64", "ENABLE_MONO")
	case "android":
		d = append(d, "UNITY_ANDROID", "PLATFORM_ANDROID", "UNITY_64", "ENABLE_IL2CPP")
	}
	d = append(d,
		"NET_STANDARD_2_1", "NET_STANDARD", "NETSTANDARD2_1", "NETSTANDARD",
		"ENABLE_LEGACY_INPUT_MANAGER", "ENABLE_UNITYWEBREQUEST", "ENABLE_PHYSICS", "ENABLE_AUDIO", "ENABLE_VIDEO",
		"ENABLE_TEXTURE_STREAMING", "ENABLE_CACHING", "ENABLE_PROFILER", "ENABLE_PROFILING", "TRACE")
	if editor {
		d = append(d, "UNITY_EDITOR", "UNITY_EDITOR_64", "UNITY_EDITOR_LINUX", "DEBUG")
	} else if flagTarget == "linux64" {
		d = append(d, "DEBUG")
	}
	d = append(d, extra...)
	seen := map[string]bool{}
	out := d[:0]
	for _, s := range d {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func listDLLs(dir string, pred func(name string) bool) []string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".dll") {
			continue
		}
		if pred == nil || pred(e.Name()) {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(out)
	return out
}

func quoteAll(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		out = append(out, `"`+p+`"`)
	}
	return out
}

type compileResult struct {
	Assembly  string   `json:"assembly"`
	Success   bool     `json:"success"`
	Sources   int      `json:"sources"`
	Refs      int      `json:"refs"`
	Errors    int      `json:"errors"`
	ErrorTop  []string `json:"error_top,omitempty"`
	Output    string   `json:"output_tail,omitempty"`
	Bytes     int64    `json:"bytes"`
	Seconds   float64  `json:"seconds"`
	Defines   []string `json:"defines"`
}

func runCompile(r *runtimeInfo, project, outDir string, editor bool) (*compileResult, error) {
	if abs, err := filepath.Abs(project); err == nil {
		project = abs
	}
	if abs, err := filepath.Abs(outDir); err == nil {
		outDir = abs
	}
	assets := filepath.Join(project, "Assets")
	csc := filepath.Join(r.Data, "DotNetSdkRoslyn", "csc.dll")
	dotnet := filepath.Join(r.Data, "NetCoreRuntime", "dotnet")
	if _, err := os.Stat(csc); err != nil {
		return nil, fmt.Errorf("缺少 Roslyn 编译器: %s", csc)
	}
	if _, err := os.Stat(dotnet); err != nil {
		return nil, fmt.Errorf("缺少 NetCore 运行时: %s", dotnet)
	}
	name := "Assembly-CSharp.dll"
	if editor {
		name = "Assembly-CSharp-Editor.dll"
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, err
	}

	var sources, refs []string
	err := filepath.WalkDir(assets, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && path != assets {
				return filepath.SkipDir
			}
			if !editor && isEditorPath(mustRel(assets, path)) && path != assets {
				return filepath.SkipDir
			}
			return nil
		}
		rel := mustRel(assets, path)
		if strings.EqualFold(d.Name(), "AssemblyInfo.cs") {
			return nil
		}
		low := strings.ToLower(d.Name())
		switch {
		case strings.HasSuffix(low, ".cs"):
			if editor != isEditorPath(rel) {
				return nil
			}
			sources = append(sources, path)
		case strings.HasSuffix(low, ".dll"):
			if !isManagedDLL(path) {
				return nil
			}
			if isPlatformSkipped(rel) {
				return nil
			}
			if !editor && isEditorPath(rel) {
				return nil
			}
			refs = append(refs, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("没有找到要编译的 .cs 源文件（editor=%v）", editor)
	}
	if !editor {
		boot := filepath.Join(outDir, "__obuild_bootstrap.cs")
		if werr := os.WriteFile(boot, []byte(bootstrapSource), 0o644); werr == nil {
			sources = append(sources, boot)
		}
	}
	sort.Strings(sources)
	sort.Strings(refs)

	// 引擎/编辑器程序集
	engDir := filepath.Join(r.Data, "Managed", "UnityEngine")
	for _, f := range listDLLs(engDir, func(n string) bool {
		if strings.HasPrefix(n, "UnityEditor") {
			return editor
		}
		return strings.HasPrefix(n, "UnityEngine")
	}) {
		refs = append(refs, f)
	}
	if editor {
		playerAsm := filepath.Join(outDir, "Assembly-CSharp.dll")
		if _, err := os.Stat(playerAsm); err != nil {
			return nil, fmt.Errorf("编译 Editor 程序集前需要先编译玩家程序集（缺少 %s）", playerAsm)
		}
		refs = append(refs, playerAsm)
	}
	// netstandard + netfx shim
	ns := filepath.Join(r.Data, "NetStandard", "ref", "2.1.0", "netstandard.dll")
	refs = append(refs, ns)
	refs = append(refs, listDLLs(filepath.Join(r.Data, "NetStandard", "compat", "2.1.0", "shims", "netfx"), nil)...)

	extra := []string{}
	if flagDefines != "" {
		for _, s := range strings.Split(flagDefines, ";") {
			if s = strings.TrimSpace(s); s != "" {
				extra = append(extra, s)
			}
		}
	}
	// 工程自定义符号来自 ProjectSettings.asset
	if pi, err := scanProject(project); err == nil {
		extra = append(extra, pi.ScriptDefines...)
	}
	defs := definesFor(r, editor, extra)

	outPath := filepath.Join(outDir, name)
	rsp := filepath.Join(outDir, strings.TrimSuffix(name, ".dll")+".rsp")
	var sb strings.Builder
	sb.WriteString("-nologo -nostdlib+ -target:library -langversion:9.0 -unsafe+ -optimize+ -debug- -deterministic\n")
	sb.WriteString("-nowarn:0618,0219,0414,0169,0649,0162,0108,0114,0672,0105,1701,1702\n")
	sb.WriteString("-define:" + strings.Join(defs, ";") + "\n")
	for _, rf := range refs {
		sb.WriteString("-r:\"" + rf + "\"\n")
	}
	for _, s := range sources {
		sb.WriteString("\"" + s + "\"\n")
	}
	if err := os.WriteFile(rsp, []byte(sb.String()), 0o644); err != nil {
		return nil, err
	}

	t0 := time.Now()
	args := []string{csc, "@" + rsp, "-out:" + outPath}
	if flagVerbose {
		fmt.Printf("  [compile] %s: %d 源文件, %d 引用, 符号 %d 个\n", name, len(sources), len(refs), len(defs))
	}
	cmd := exec.Command(dotnet, args...)
	cmd.Env = append(os.Environ(), "DOTNET_ROOT="+filepath.Join(r.Data, "NetCoreRuntime"), "DOTNET_CLI_TELEMETRY_OPTOUT=1", "DOTNET_NOLOGO=1", "HOME="+os.Getenv("HOME"))
	cmd.Dir = filepath.Dir(outDir)
	out, runErr := cmd.CombinedOutput()
	res := &compileResult{Assembly: name, Sources: len(sources), Refs: len(refs), Seconds: time.Since(t0).Seconds(), Defines: defs}
	// 解析错误（形如 "path.cs(12,3): error CSxxxx: ..." 或 "error CS2001: ..."）
	errLines := []string{}
	codeCount := map[string]int{}
	for _, l := range strings.Split(string(out), "\n") {
		l = strings.TrimRight(l, "\r")
		i := strings.Index(l, "error CS")
		if i < 0 || strings.Contains(l, "warning") {
			continue
		}
		errLines = append(errLines, l)
		code := l[i:]
		if len(code) > 11 {
			code = code[:11]
		}
		codeCount[code]++
	}
	res.Errors = len(errLines)
	for c, n := range codeCount {
		res.ErrorTop = append(res.ErrorTop, fmt.Sprintf("%s×%d", c, n))
	}
	sort.Strings(res.ErrorTop)
	if runErr == nil && res.Errors == 0 {
		if st, err := os.Stat(outPath); err == nil {
			res.Success = true
			res.Bytes = st.Size()
		}
	}
	// 输出尾部（截断）
	tail := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(tail) > 12 {
		tail = tail[len(tail)-12:]
	}
	res.Output = strings.Join(tail, "\n")
	// 保存完整日志
	_ = os.WriteFile(filepath.Join(outDir, strings.TrimSuffix(name, ".dll")+".log"), out, 0o644)

	if !res.Success {
		// 打印前 15 条错误
		fmt.Fprintf(os.Stderr, "  [compile] %s 失败: %d 个错误 (%d 源文件, %.1fs)\n", name, res.Errors, len(sources), res.Seconds)
		for i, l := range errLines {
			if i >= 15 {
				fmt.Fprintf(os.Stderr, "    … 其余 %d 条见 %s\n", len(errLines)-15, filepath.Join(outDir, strings.TrimSuffix(name, ".dll")+".log"))
				break
			}
			fmt.Fprintln(os.Stderr, "   ", l)
		}
		if res.Errors == 0 {
			fmt.Fprintln(os.Stderr, res.Output)
		}
		return res, &compileError{msg: fmt.Sprintf("%s 编译失败（%d 错误）", name, res.Errors)}
	}
	fmt.Printf("  [compile] %s OK  %d 源文件 → %.1f KB, %.1fs\n", name, len(sources), float64(res.Bytes)/1024, res.Seconds)
	return res, nil
}

func mustRel(base, p string) string {
	r, err := filepath.Rel(base, p)
	if err != nil {
		return p
	}
	return r
}

func cmdCompile() error {
	if len(positional) < 1 || flagOut == "" {
		return errors.New("用法: obuild compile <project> --out DIR")
	}
	r, err := findRuntime()
	if err != nil {
		return err
	}
	if _, err := runCompile(r, positional[0], flagOut, false); err != nil {
		return err
	}
	if flagEditor {
		if _, err := runCompile(r, positional[0], flagOut, true); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------- assemble

var bclAllow = []string{
	"mscorlib.dll", "System.dll", "System.Core.dll", "System.Xml.dll", "System.Xml.Linq.dll",
	"System.Xml.Serialization.dll", "System.Configuration.dll", "System.Data.dll", "System.Drawing.dll",
	"System.Numerics.dll", "System.Runtime.Serialization.dll", "System.Security.dll", "System.Transactions.dll",
	"System.Web.dll", "System.ServiceModel.dll", "System.ServiceModel.Web.dll", "System.Windows.dll",
	"System.IO.Compression.dll", "System.IO.Compression.FileSystem.dll", "System.ComponentModel.Composition.dll",
	"System.ComponentModel.DataAnnotations.dll", "System.Net.dll", "System.Net.Http.dll",
	"Mono.Security.dll", "Mono.Posix.dll", "Mono.CSharp.dll", "Microsoft.CSharp.dll", "Accessibility.dll",
	"CustomMarshalers.dll", "I18N.dll", "I18N.CJK.dll", "I18N.MidEast.dll", "I18N.Other.dll", "I18N.Rare.dll", "I18N.West.dll",
	"System.Runtime.CompilerServices.Unsafe.dll", "System.Threading.Tasks.Extensions.dll", "System.Buffers.dll",
	"System.Memory.dll", "System.ValueTuple.dll",
}

type assembleResult struct {
	OutDir       string   `json:"out_dir"`
	Executable   string   `json:"executable"`
	ProductName  string   `json:"product_name"`
	Files        int      `json:"files"`
	Bytes        int64    `json:"bytes"`
	PluginDLLs   []string `json:"plugin_dlls"`
	BCLDLLs      int      `json:"bcl_dlls"`
	ManagedDLLs  int      `json:"managed_unity_dlls"`
	Missing      []string `json:"missing_playerdata"`
	ReadyToBoot  bool     `json:"ready_to_boot"`
}

func copyFile(src, dst string, mode os.FileMode) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return 0, err
	}
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return n, err
}

func copyDir(src, dst string, filter func(rel string) bool) (int, int64, error) {
	files := 0
	var total int64
	err := filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := mustRel(src, path)
		if d.IsDir() {
			return nil
		}
		if filter != nil && !filter(rel) {
			return nil
		}
		dstPath := filepath.Join(dst, rel)
		fi, _ := d.Info()
		mode := os.FileMode(0o644)
		if fi != nil {
			mode = fi.Mode().Perm()
		}
		n, err := copyFile(path, dstPath, mode)
		if err != nil {
			return err
		}
		files++
		total += n
		return nil
	})
	return files, total, err
}

func sanitizeName(s string) string {
	s = strings.TrimSpace(s)
	re := regexp.MustCompile(`[\\/:*?"<>|]`)
	s = re.ReplaceAllString(s, "_")
	if s == "" {
		s = "Game"
	}
	return s
}

func assemble(r *runtimeInfo, project, outDir, compiledDir string) (*assembleResult, error) {
	pi, err := scanProject(project)
	if err != nil {
		return nil, err
	}
	product := sanitizeName(pi.ProductName)
	tmpl := r.linux64Template()
	if _, err := os.Stat(tmpl); err != nil {
		return nil, fmt.Errorf("缺少 Linux64 播放器模板: %s", tmpl)
	}
	playerAsm := filepath.Join(compiledDir, "Assembly-CSharp.dll")
	if _, err := os.Stat(playerAsm); err != nil {
		return nil, fmt.Errorf("缺少已编译的玩家程序集 %s，请先执行 obuild compile", playerAsm)
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, err
	}
	exe := filepath.Join(outDir, product+".x86_64")
	dataDir := filepath.Join(outDir, product+"_Data")
	_ = os.RemoveAll(dataDir)

	res := &assembleResult{OutDir: outDir, Executable: exe, ProductName: product}

	// 1) 可执行与引擎共享库
	if n, err := copyFile(filepath.Join(tmpl, "LinuxPlayer"), exe, 0o755); err != nil {
		return nil, err
	} else {
		res.Files++
		res.Bytes += n
	}
	if n, err := copyFile(filepath.Join(tmpl, "UnityPlayer.so"), filepath.Join(outDir, "UnityPlayer.so"), 0o755); err != nil {
		return nil, err
	} else {
		res.Files++
		res.Bytes += n
	}

	// 2) 模板 Data/Managed（UnityEngine 模块）、MonoBleedingEdge、Resources
	for _, sub := range []string{"Managed", "MonoBleedingEdge", "Resources"} {
		f, b, err := copyDir(filepath.Join(tmpl, "Data", sub), filepath.Join(dataDir, sub), nil)
		if err != nil {
			return nil, err
		}
		res.Files += f
		res.Bytes += b
	}
	ents, _ := os.ReadDir(filepath.Join(dataDir, "Managed"))
	for _, e := range ents {
		if strings.HasSuffix(strings.ToLower(e.Name()), ".dll") {
			res.ManagedDLLs++
		}
	}

	// 2.5) Resources/unity_builtin_extra：自产内置额外资源文件（少量内置 Shader 占位对象）
	if _, serr := os.Stat(filepath.Join(dataDir, "Resources", "unity_builtin_extra")); serr != nil {
		if n, werr := writeBuiltinExtra(dataDir, r.VerFull); werr == nil {
			res.Files++
			res.Bytes += n
		}
	}
	// 3) Mono BCL（unityjit-linux 运行时程序集）
	bclDir := filepath.Join(r.Data, "MonoBleedingEdge", "lib", "mono", "unityjit-linux")
	for _, b := range bclAllow {
		src := filepath.Join(bclDir, b)
		if _, err := os.Stat(src); err != nil {
			continue
		}
		n, err := copyFile(src, filepath.Join(dataDir, "Managed", b), 0o644)
		if err != nil {
			return nil, err
		}
		res.BCLDLLs++
		res.Files++
		res.Bytes += n
	}

	// 4) 用户脚本程序集
	if n, err := copyFile(playerAsm, filepath.Join(dataDir, "Managed", "Assembly-CSharp.dll"), 0o644); err != nil {
		return nil, err
	} else {
		res.Files++
		res.Bytes += n
	}
	if flagEditor {
		ed := filepath.Join(compiledDir, "Assembly-CSharp-Editor.dll")
		if _, err := os.Stat(ed); err == nil {
			if n, err := copyFile(ed, filepath.Join(dataDir, "Managed", "Assembly-CSharp-Editor.dll"), 0o644); err == nil {
				res.Files++
				res.Bytes += n
			}
		}
	}

	// 5) Assets 下托管的预编译插件（非 Editor、非其它平台目录）
	assets := filepath.Join(project, "Assets")
	_ = filepath.WalkDir(assets, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".dll") || !isManagedDLL(path) {
			return nil
		}
		rel := mustRel(assets, path)
		if isEditorPath(rel) || isPlatformSkipped(rel) {
			return nil
		}
		n, err := copyFile(path, filepath.Join(dataDir, "Managed", filepath.Base(path)), 0o644)
		if err == nil {
			res.PluginDLLs = append(res.PluginDLLs, filepath.Base(path))
			res.Files++
			res.Bytes += n
		}
		return nil
	})
	sort.Strings(res.PluginDLLs)

	// 6) playerdata 缺口检查（Unity 原生构建期生成的序列化文件）
	required := []string{"globalgamemanagers", "globalgamemanagers.assets", "level0", "sharedassets0.assets", "boot.config"}
	for _, f := range required {
		if _, err := os.Stat(filepath.Join(dataDir, f)); err != nil {
			res.Missing = append(res.Missing, f)
		}
	}
	res.ReadyToBoot = len(res.Missing) == 0
	return res, nil
}

func printAssemble(a *assembleResult, willFill bool) {
	fmt.Printf("  [assemble] %s\n", a.OutDir)
	fmt.Printf("    可执行文件     : %s\n", filepath.Base(a.Executable))
	fmt.Printf("    文件/体积      : %d 个, %.1f MB\n", a.Files, float64(a.Bytes)/1e6)
	fmt.Printf("    UnityEngine 模块: %d, Mono BCL: %d, 用户插件: %d\n", a.ManagedDLLs, a.BCLDLLs, len(a.PluginDLLs))
	if a.ReadyToBoot {
		fmt.Println("    playerdata     : 齐全，可直接启动")
	} else {
		if willFill {
			fmt.Printf("    playerdata     : 待生成 %d 项 [%s] → 第 4 段由原生管线补齐\n", len(a.Missing), strings.Join(a.Missing, ", "))
		} else {
			fmt.Printf("    playerdata     : 缺 %d 项 [%s]\n", len(a.Missing), strings.Join(a.Missing, ", "))
		}
	}
}

func cmdAssemble() error {
	if len(positional) < 1 || flagOut == "" {
		return errors.New("用法: obuild assemble <project> --out DIR [--compiled DIR]")
	}
	r, err := findRuntime()
	if err != nil {
		return err
	}
	compiled := flagCompiled
	if compiled == "" {
		compiled = filepath.Join(flagOut, "compiled")
	}
	a, err := assemble(r, positional[0], flagOut, compiled)
	if err != nil {
		return err
	}
	printAssemble(a, false)
	b, _ := json.MarshalIndent(a, "", "  ")
	_ = os.WriteFile(filepath.Join(flagOut, "obuild-assemble.json"), b, 0o644)
	return nil
}

// ---------------------------------------------------------------- build

func cmdBuild() error {
	if len(positional) < 1 || flagOut == "" {
		return errors.New("用法: obuild build <project> --out DIR")
	}
	r, err := findRuntime()
	if err != nil {
		return err
	}
	if os.Getenv("OBUILD_PURE_GO_AUDIO") == "" {
		fsbToolDir = filepath.Join(r.Data, "Tools", "FSBTool")
	} else {
		fsbToolDir = "" // 强制纯 Go 路线（oggvorbis 解码 + 自写 FSB5 PCM16），验证不依赖 FSBTool
	}
	project := positional[0]
	absOut, _ := filepath.Abs(flagOut)
	compiled := filepath.Join(absOut, "compiled")
	fmt.Printf("obuild %s — 开放构建管线 MVP（不启动 Unity 编辑器）\n", obuildVersion)
	fmt.Printf("工程   : %s\n运行时 : %s (Unity %s)\n输出   : %s\n", project, r.Root, r.VerString, absOut)
	t0 := time.Now()

	pi, err := scanProject(project)
	if err != nil {
		return err
	}
	fmt.Printf("\n[1/4 scan]\n")
	fmt.Printf("  %s %s，%d 个 .cs（玩家 %d / Editor %d），%d 个场景，%d 个托管插件, %.1f MB 资源\n",
		pi.ProductName, pi.BundleVersion, pi.ScriptTotal, pi.ScriptPlayer, pi.ScriptEditor, len(pi.Scenes), pi.PrecompiledDLL, float64(pi.TotalBytes)/1e6)

	var summary = map[string]any{}
	fmt.Printf("\n[2/4 compile]\n")
	pr, err := runCompile(r, project, compiled, false)
	summary["compile_player"] = pr
	if err != nil {
		fmt.Println("\n[3/4 assemble] 跳过：脚本未通过编译")
		fmt.Println("[4/4 playerdata] 跳过")
		return err
	}
	if flagEditor {
		if _, err := runCompile(r, project, compiled, true); err != nil {
			fmt.Println("  提示: Editor 程序集编译失败不会阻止玩家构建（仅影响编辑器脚本）")
		}
	}

	fmt.Printf("\n[3/4 assemble]\n")
	a, err := assemble(r, project, absOut, compiled)
	if err != nil {
		return err
	}
	printAssemble(a, true)
	summary["assemble"] = a

	fmt.Printf("\n[4/4 playerdata]\n")
	pdTempl := flagPDTempl
	if pdTempl == "" {
		pdTempl = os.Getenv("OBUILD_PLAYERDATA_TEMPLATE")
	}
	ready := false
	// 默认使用内嵌 playerdata 骨架（不再依赖外部 --playerdata-template）
	pd, perr := transplantPlayerdata(r, project, absOut, compiled, pdTempl, a)
	if perr != nil {
		return perr
	}
	summary["playerdata"] = pd
	ready = true

	runInfo := map[string]any{}
	if flagRun && ready {
		fmt.Printf("\n[run] 启动 %s（%ds 超时，日志写入 run.log）\n", filepath.Base(a.Executable), flagTimeout)
		runInfo = tryRun(a.Executable, absOut, time.Duration(flagTimeout)*time.Second)
		for k, v := range runInfo {
			fmt.Printf("  %s: %v\n", k, v)
		}
	} else if flagRun && !ready {
		fmt.Println("\n[run] 跳过：playerdata 未生成，播放器会在 FindDataPath 处退出")
	}
	summary["run"] = runInfo
	summary["total_seconds"] = time.Since(t0).Seconds()
	b, _ := json.MarshalIndent(summary, "", "  ")
	_ = os.WriteFile(filepath.Join(absOut, "obuild-build.json"), b, 0o644)
	fmt.Printf("\n完成，用时 %.1fs。清单: %s\n", time.Since(t0).Seconds(), filepath.Join(absOut, "obuild-build.json"))
	return nil
}

func tryRun(exe, dir string, timeout time.Duration) map[string]any {
	res := map[string]any{}
	logPath := filepath.Join(dir, "run.log")
	cmd := exec.Command(exe, "-batchmode", "-nographics", "-logFile", "-")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "DISPLAY=", "SDL_VIDEODRIVER=dummy")
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Start(); err != nil {
		res["start_error"] = err.Error()
		return res
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				res["exit_code"] = ee.ExitCode()
			} else {
				res["exit_code"] = -1
			}
		} else {
			res["exit_code"] = 0
		}
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		<-done
		res["exit_code"] = "timeout"
	}
	raw := buf.String()
	_ = os.WriteFile(logPath, []byte(raw), 0o644)
	res["log"] = logPath
	lines := strings.Split(strings.ReplaceAll(raw, "\r", ""), "\n")
	eng := ""
	boot := ""
	exceptions := 0
	missing := 0
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "Initialize engine version:"):
			eng = strings.TrimSpace(l)
		case strings.HasPrefix(l, "- Loaded All Assemblies"):
			boot = strings.TrimSpace(l)
		case strings.Contains(l, "Exception"):
			exceptions++
		case strings.HasPrefix(l, "FindDataPath:"):
			missing++
		}
	}
	if eng != "" {
		res["engine"] = eng
	}
	if boot != "" {
		res["mono"] = boot
	}
	if missing > 0 {
		res["find_data_path_errors"] = missing
	}
	res["exceptions"] = exceptions
	res["log_lines"] = len(lines)
	// 以 "Begin MonoManager ReloadAssembly" 之后的首批非样板行作为 head，便于看真实加载情况
	head := []string{}
	started := false
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "\"") || strings.HasPrefix(t, "[UnityMemory]") || strings.HasPrefix(t, "ALSA") || strings.HasPrefix(t, "FMOD") {
			continue
		}
		if strings.Contains(l, "Mono path[0]") || strings.Contains(l, "Begin MonoManager") {
			started = true
		}
		if started {
			head = append(head, t)
		}
		if len(head) >= 6 {
			break
		}
	}
	if len(head) > 0 {
		res["loading"] = strings.Join(head, " | ")
	}
	return res
}

// ---------------------------------------------------------------- playerdata（参考构建移植）

// bootstrapSource 注入到玩家程序集：由 RuntimeInitializeOnLoads.json 在 BeforeSceneLoad 时机调用一次，
// 再用反射按 Unity 的时机顺序调度用户标注的 [RuntimeInitializeOnLoadMethod] 方法（含 AfterSceneLoad）。
const bootstrapSource = `// <auto-generated> obuild bootstrap </auto-generated>
using System;
using System.Collections.Generic;
using System.Globalization;
using System.IO;
using System.Reflection;
using UnityEngine;
using UnityEngine.SceneManagement;

namespace Obuild
{
    internal static class Bootstrap
    {
        private static readonly List<MethodInfo> s_afterScene = new List<MethodInfo>();
        private static readonly List<MethodInfo> s_beforeScene = new List<MethodInfo>();
        private static bool s_firstScene = true;
        internal static readonly Dictionary<long, UnityEngine.Object> Objects = new Dictionary<long, UnityEngine.Object>();
        private static bool s_hooked;

        [RuntimeInitializeOnLoadMethod(RuntimeInitializeLoadType.BeforeSceneLoad)]
        private static void Run()
        {
            try
            {
                // 预加载 Resources 里的 Shader（Shader.Find 只命中已加载的 Shader）
                try
                {
                    string[] shaderRes = { "efficientblur", "fillcrop", "softmask", "tmp_sdf (softmaskable)", "tmp_sdf-mobile (softmaskable)", "tmp_sprite (softmaskable)", "translucentimage", "translucentimage (softmaskable)", "ui-default-softmaskable" };
                    for (int i = 0; i < shaderRes.Length; i++) Resources.Load<Shader>(shaderRes[i]);
                }
                catch { }
                var methods = new List<KeyValuePair<RuntimeInitializeLoadType, MethodInfo>>();
                var allTypes = new List<Type>();
                // 扫描全部已加载程序集（Assembly-CSharp + 插件 DLL：UniTask、TextMeshPro 等也可能带启动标注）
                foreach (var asm in AppDomain.CurrentDomain.GetAssemblies())
                {
                    Type[] ts;
                    try { ts = asm.GetTypes(); }
                    catch (ReflectionTypeLoadException e) { ts = Array.FindAll(e.Types, t => t != null); }
                    catch { continue; }
                    for (int i = 0; i < ts.Length; i++) if (ts[i] != null) allTypes.Add(ts[i]);
                }
                foreach (var t in allTypes)
                {
                    if (t == typeof(Bootstrap)) continue; // 不调度引导类自身，避免递归
                    MethodInfo[] ms;
                    try
                    {
                        ms = t.GetMethods(BindingFlags.Static | BindingFlags.Public | BindingFlags.NonPublic | BindingFlags.DeclaredOnly);
                    }
                    catch { continue; }
                    foreach (var m in ms)
                    {
                        object[] attrs;
                        try { attrs = m.GetCustomAttributes(typeof(RuntimeInitializeOnLoadMethodAttribute), false); }
                        catch { continue; }
                        if (attrs == null || attrs.Length == 0) continue;
                        var lt = ((RuntimeInitializeOnLoadMethodAttribute)attrs[0]).loadType;
                        methods.Add(new KeyValuePair<RuntimeInitializeLoadType, MethodInfo>(lt, m));
                    }
                }
                var order = new RuntimeInitializeLoadType[]
                {
                    RuntimeInitializeLoadType.SubsystemRegistration,
                    RuntimeInitializeLoadType.AfterAssembliesLoaded,
                    RuntimeInitializeLoadType.BeforeSplashScreen,
                };
                foreach (var lt in order)
                {
                    for (int i = 0; i < methods.Count; i++)
                    {
                        if (methods[i].Key == lt) Invoke(methods[i].Value);
                    }
                }
                // BeforeSceneLoad 的用户方法延后到首场景加载回调里执行：
                // 在本播放器里“首场景加载前”直接调 SceneManager.LoadScene 会在原生层段错误。
                for (int i = 0; i < methods.Count; i++)
                {
                    if (methods[i].Key == RuntimeInitializeLoadType.BeforeSceneLoad) s_beforeScene.Add(methods[i].Value);
                    if (methods[i].Key == RuntimeInitializeLoadType.AfterSceneLoad) s_afterScene.Add(methods[i].Value);
                }
                if (!s_hooked)
                {
                    s_hooked = true;
                    SceneManager.sceneLoaded += OnSceneLoaded;
                }
            }
            catch (Exception e)
            {
                Debug.LogException(e);
            }
        }

        private static void OnSceneLoaded(Scene scene, LoadSceneMode mode)
        {
            try { SceneBuilder.BuildFor(scene); }
            catch (Exception e) { Debug.LogException(e); }
            GuardUnsupportedShaders(scene);
            if (s_firstScene)
            {
                s_firstScene = false;
                var before = new List<MethodInfo>(s_beforeScene);
                s_beforeScene.Clear();
                for (int i = 0; i < before.Count; i++) Invoke(before[i]);
            }
            try
            {
                var list = new List<MethodInfo>(s_afterScene);
                s_afterScene.Clear();
                for (int i = 0; i < list.Count; i++) Invoke(list[i]);
            }
            catch (Exception e)
            {
                Debug.LogException(e);
            }
        }

        // 占位 Shader（无 GPU 编译产物）在引擎里 isSupported=false，Shader.Find 返回 null，
        // 依赖它的脚本（TranslucentImageSource.Start 等）会空引用：在 Start 之前禁用这些组件。
        private static readonly HashSet<string> s_shaderGuard = new HashSet<string> {
            "TranslucentImage.TranslucentImageSource"
        };
        private static void GuardUnsupportedShaders(Scene scene)
        {
            try
            {
                var roots = scene.GetRootGameObjects();
                for (int i = 0; i < roots.Length; i++)
                {
                    if (roots[i] == null) continue;
                    var comps = roots[i].GetComponentsInChildren<MonoBehaviour>(true);
                    for (int j = 0; j < comps.Length; j++)
                    {
                        var c = comps[j];
                        if (c != null && s_shaderGuard.Contains(c.GetType().FullName)) c.enabled = false;
                    }
                }
            }
            catch { }
        }

        private static void Invoke(MethodInfo m)
        {
            try
            {
                if (m.GetParameters().Length == 0) m.Invoke(null, null);
            }
            catch (Exception e)
            {
                Debug.LogException(e);
            }
        }
    }

    // 运行时场景构建器：读取 <Data>/obuild-scenes/<Scene>.obplan，按 Unity YAML 的对象/字段重建场景。
    internal static class SceneBuilder
    {
        private sealed class Doc
        {
            public int cls;
            public long fid;
            public long go;
            public readonly Dictionary<string, string> kv = new Dictionary<string, string>();
            public readonly Dictionary<string, List<string>> blocks = new Dictionary<string, List<string>>();
            public string Get(string k) { string v; return kv.TryGetValue(k, out v) ? v : ""; }
            public bool Has(string k) { return kv.ContainsKey(k); }
        }

        private static readonly HashSet<string> MetaKeys = new HashSet<string> { "m_Enabled", "m_GameObject", "m_Name", "class", "m_Script", "m_EditorHideFlags", "m_EditorClassIdentifier", "m_ObjectHideFlags" };

        public static void BuildFor(Scene scene)
        {
            string path = Path.Combine(Path.Combine(Application.dataPath, "obuild-scenes"), scene.name + ".obplan");
            if (!File.Exists(path)) return;
            Bootstrap.Objects.Clear();
            List<Doc> docs = Parse(File.ReadAllLines(path));

            var rtGos = new HashSet<long>();
            foreach (var d in docs) if (d.cls == 224) rtGos.Add(d.go);

            foreach (var root in scene.GetRootGameObjects()) UnityEngine.Object.DestroyImmediate(root);

            var gos = new Dictionary<long, GameObject>();
            foreach (var d in docs)
            {
                if (d.cls != 1) continue;
                string name = d.Get("m_Name"); if (name.Length == 0) name = "GameObject";
                GameObject go = rtGos.Contains(d.fid) ? new GameObject(name, typeof(RectTransform)) : new GameObject(name);
                int layer; if (int.TryParse(d.Get("m_Layer"), NumberStyles.Integer, CultureInfo.InvariantCulture, out layer)) go.layer = layer;
                string tag = d.Get("m_TagString");
                if (tag.Length > 0 && tag != "Untagged") { try { go.tag = tag; } catch { } }
                go.SetActive(false);
                gos[d.fid] = go; Bootstrap.Objects[d.fid] = go;
            }

            var trans = new Dictionary<long, Transform>();
            var trDocs = new List<Doc>();
            foreach (var d in docs)
            {
                if (d.cls != 4 && d.cls != 224) continue;
                GameObject go; if (!gos.TryGetValue(d.go, out go)) continue;
                Transform t = go.transform;
                trans[d.fid] = t; Bootstrap.Objects[d.fid] = t; trDocs.Add(d);
            }
            foreach (var d in trDocs)
            {
                Transform t = trans[d.fid];
                long pf = RefId(d.Get("m_Father"));
                Transform pt; if (pf != 0 && trans.TryGetValue(pf, out pt)) t.SetParent(pt, false);
                if (d.Has("m_LocalPosition")) t.localPosition = Vec3(d.Get("m_LocalPosition"));
                if (d.Has("m_LocalRotation")) t.localRotation = Quat(d.Get("m_LocalRotation"));
                Vector3 sc = Vec3(d.Get("m_LocalScale"));
                if (!(sc.x == 0f && sc.y == 0f && sc.z == 0f)) t.localScale = sc;
                var rt = t as RectTransform;
                if (rt != null)
                {
                    if (d.Has("m_SizeDelta")) rt.sizeDelta = Vec2(d.Get("m_SizeDelta"));
                    if (d.Has("m_AnchorMin")) rt.anchorMin = Vec2(d.Get("m_AnchorMin"));
                    if (d.Has("m_AnchorMax")) rt.anchorMax = Vec2(d.Get("m_AnchorMax"));
                    if (d.Has("m_Pivot")) rt.pivot = Vec2(d.Get("m_Pivot"));
                    if (d.Has("m_AnchoredPosition")) rt.anchoredPosition = Vec2(d.Get("m_AnchoredPosition"));
                }
            }

            int comps = 0, mbs = 0, mbFail = 0, mbFields = 0;
            foreach (var d in docs)
            {
                if (d.cls == 1 || d.cls == 4 || d.cls == 224) continue;
                GameObject go; if (!gos.TryGetValue(d.go, out go)) continue;
                if (d.cls == 114)
                {
                    mbs++;
                    Type ty = FindType(d.Get("class"));
                    if (ty == null || !typeof(Component).IsAssignableFrom(ty)) { mbFail++; continue; }
                    Component c = null;
                    try { c = go.AddComponent(ty); } catch { mbFail++; continue; }
                    Bootstrap.Objects[d.fid] = c;
                    mbFields += ApplyFields(c, d);
                }
                else
                {
                    Component c = AddBuiltin(go, d.cls);
                    if (c == null) continue;
                    Bootstrap.Objects[d.fid] = c;
                    ConfigureBuiltin(c, d);
                    comps++;
                }
            }

            foreach (var d in docs)
            {
                if (d.cls != 1) continue;
                GameObject go; if (gos.TryGetValue(d.fid, out go)) go.SetActive(d.Get("m_IsActive") != "0");
            }
            Debug.Log("[obuild] scene built: " + scene.name + " gos=" + gos.Count + " tr=" + trans.Count + " mb=" + mbs + " mb_fail=" + mbFail + " fields=" + mbFields + " comps=" + comps);
        }

        // ---------------- plan 解析 ----------------
        private static List<Doc> Parse(string[] lines)
        {
            var docs = new List<Doc>();
            Doc cur = null;
            for (int i = 0; i < lines.Length; i++)
            {
                string ln = lines[i];
                if (ln.StartsWith("OBPLAN") || ln.StartsWith("NAME")) continue;
                if (ln == "END") { if (cur != null) { docs.Add(cur); cur = null; } continue; }
                if (ln.StartsWith("OBJ\t"))
                {
                    cur = new Doc();
                    string[] p = ln.Split('\t');
                    if (p.Length >= 4)
                    {
                        int.TryParse(p[1], NumberStyles.Integer, CultureInfo.InvariantCulture, out cur.cls);
                        long.TryParse(p[2], NumberStyles.Integer, CultureInfo.InvariantCulture, out cur.fid);
                        long.TryParse(p[3], NumberStyles.Integer, CultureInfo.InvariantCulture, out cur.go);
                    }
                    continue;
                }
                if (cur == null) continue;
                if (ln.StartsWith("K\t"))
                {
                    string body = ln.Substring(2);
                    int t = body.IndexOf('\t');
                    if (t > 0) cur.kv[body.Substring(0, t)] = body.Substring(t + 1);
                    else cur.kv[body] = "";
                }
                else if (ln.StartsWith("B\t"))
                {
                    string body = ln.Substring(2);
                    int t = body.IndexOf('\t');
                    if (t > 0) cur.blocks[body.Substring(0, t)] = new List<string>(body.Substring(t + 1).Split('\x1f'));
                }
            }
            return docs;
        }

        // ---------------- 类型与字段 ----------------
        private static Type FindType(string name)
        {
            if (string.IsNullOrEmpty(name) || name == "?") return null;
            Assembly[] asms;
            try { asms = AppDomain.CurrentDomain.GetAssemblies(); } catch { return null; }
            Type fallback = null;
            foreach (var a in asms)
            {
                string an = a.GetName().Name;
                if (an == "mscorlib" || an.StartsWith("System") || an.StartsWith("Mono.") || an.StartsWith("UnityEngine")) continue;
                Type[] ts;
                try { ts = a.GetTypes(); } catch { continue; }
                foreach (var t in ts)
                {
                    if (t == null || t.Name != name) continue;
                    if (t.Namespace != null && t.Namespace.StartsWith("Obuild")) continue;
                    if (typeof(Component).IsAssignableFrom(t)) return t;
                    if (fallback == null) fallback = t;
                }
            }
            return fallback;
        }

        private static int ApplyFields(Component c, Doc d)
        {
            int n = 0;
            Type t = c.GetType();
            var keys = new List<string>(d.kv.Keys);
            foreach (var bk in d.blocks.Keys) if (!d.kv.ContainsKey(bk)) keys.Add(bk);
            foreach (var key in keys)
            {
                if (MetaKeys.Contains(key)) continue;
                FieldInfo f = null;
                for (Type bt = t; bt != null && bt != typeof(object) && f == null; bt = bt.BaseType)
                    f = bt.GetField(key, BindingFlags.Instance | BindingFlags.Public | BindingFlags.NonPublic | BindingFlags.DeclaredOnly);
                if (f == null) continue;
                try
                {
                    List<string> block = null; d.blocks.TryGetValue(key, out block);
                    object v = ParseVal(f.FieldType, d.Get(key), block);
                    if (v == null && f.FieldType.IsValueType) continue;
                    f.SetValue(c, v);
                    n++;
                }
                catch { }
            }
            return n;
        }

        private static object ParseVal(Type t, string raw, List<string> block)
        {
            raw = raw == null ? "" : raw.Trim();
            if (t == typeof(string)) return Unquote(raw);
            if (t == typeof(bool)) return raw == "1" || raw == "true";
            if (t == typeof(int)) return int.Parse(raw, CultureInfo.InvariantCulture);
            if (t == typeof(uint)) return uint.Parse(raw, CultureInfo.InvariantCulture);
            if (t == typeof(long)) return long.Parse(raw, CultureInfo.InvariantCulture);
            if (t == typeof(float)) return float.Parse(raw, CultureInfo.InvariantCulture);
            if (t == typeof(double)) return double.Parse(raw, CultureInfo.InvariantCulture);
            if (t.IsEnum) { int iv; if (int.TryParse(raw, out iv)) return Enum.ToObject(t, iv); return Enum.Parse(t, raw, true); }
            if (t == typeof(Vector2)) return Vec2(raw);
            if (t == typeof(Vector3)) return Vec3(raw);
            if (t == typeof(Vector4)) { Vector3 v = Vec3(raw); return new Vector4(v.x, v.y, v.z, Num(raw, "w", 0f)); }
            if (t == typeof(Quaternion)) return Quat(raw);
            if (t == typeof(Color)) return new Color(Num(raw, "r", 0f), Num(raw, "g", 0f), Num(raw, "b", 0f), Num(raw, "a", 1f));
            if (t == typeof(Rect)) return new Rect(Num(raw, "x", 0f), Num(raw, "y", 0f), Num(raw, "width", 0f), Num(raw, "height", 0f));
            if (t == typeof(LayerMask)) return (LayerMask)(int)Num(raw, "m_Bits", 0f);
            if (typeof(UnityEngine.Object).IsAssignableFrom(t))
            {
                long fid = RefId(raw);
                UnityEngine.Object o;
                if (fid != 0 && Bootstrap.Objects.TryGetValue(fid, out o) && t.IsInstanceOfType(o)) return o;
                return null;
            }
            if (t.IsArray && block != null)
            {
                Type et = t.GetElementType();
                var items = new List<object>();
                foreach (var b in block)
                {
                    if (!b.StartsWith("- ")) continue;
                    try { items.Add(ParseVal(et, b.Substring(2), null)); } catch { }
                }
                Array arr = Array.CreateInstance(et, items.Count);
                for (int i = 0; i < items.Count; i++) arr.SetValue(items[i], i);
                return arr;
            }
            if (t.IsGenericType && t.GetGenericTypeDefinition() == typeof(List<>) && block != null)
            {
                Type et = t.GetGenericArguments()[0];
                var list = (System.Collections.IList)Activator.CreateInstance(t);
                foreach (var b in block)
                {
                    if (!b.StartsWith("- ")) continue;
                    try { list.Add(ParseVal(et, b.Substring(2), null)); } catch { }
                }
                return list;
            }
            return null;
        }

        private static string Unquote(string s)
        {
            if (s.Length >= 2 && ((s[0] == '"' && s[s.Length - 1] == '"') || (s[0] == '\'' && s[s.Length - 1] == '\''))) return s.Substring(1, s.Length - 2);
            return s;
        }

        private static long RefId(string raw)
        {
            if (string.IsNullOrEmpty(raw)) return 0;
            int i = raw.IndexOf("fileID:", StringComparison.Ordinal);
            if (i < 0) return 0;
            string rest = raw.Substring(i + 7).Trim();
            int j = rest.IndexOfAny(new[] { ',', '}' });
            if (j >= 0) rest = rest.Substring(0, j);
            long n; long.TryParse(rest.Trim(), NumberStyles.Integer, CultureInfo.InvariantCulture, out n);
            return n;
        }

        private static float Num(string raw, string key, float def)
        {
            if (string.IsNullOrEmpty(raw)) return def;
            int i = raw.IndexOf(key + ":", StringComparison.Ordinal);
            if (i < 0) return def;
            string rest = raw.Substring(i + key.Length + 1).Trim();
            int j = rest.IndexOfAny(new[] { ',', '}' });
            if (j >= 0) rest = rest.Substring(0, j);
            float v;
            if (float.TryParse(rest.Trim(), NumberStyles.Float, CultureInfo.InvariantCulture, out v)) return v;
            return def;
        }

        private static Vector2 Vec2(string s) { return new Vector2(Num(s, "x", 0f), Num(s, "y", 0f)); }
        private static Vector3 Vec3(string s) { return new Vector3(Num(s, "x", 0f), Num(s, "y", 0f), Num(s, "z", 0f)); }
        private static Quaternion Quat(string s) { return new Quaternion(Num(s, "x", 0f), Num(s, "y", 0f), Num(s, "z", 0f), Num(s, "w", 1f)); }

        private static bool B(string raw) { return raw == "1" || raw == "true"; }

        // ---------------- 内建组件 ----------------
        private static Component AddBuiltin(GameObject go, int cls)
        {
            try
            {
                switch (cls)
                {
                    case 20: return go.AddComponent<Camera>();
                    case 108: return go.AddComponent<Light>();
                    case 223: { var c = go.AddComponent<Canvas>(); return c; }
                    case 225: return go.AddComponent<CanvasGroup>();
                    case 81: return go.AddComponent<AudioListener>();
                    case 82: return go.AddComponent<AudioSource>();
                    case 65: return go.AddComponent<BoxCollider>();
                    case 135: return go.AddComponent<SphereCollider>();
                    case 136: return go.AddComponent<CapsuleCollider>();
                    case 54: return go.AddComponent<Rigidbody>();
                    case 212: return go.AddComponent<SpriteRenderer>();
                    default: return null;
                }
            }
            catch { return null; }
        }

        private static void ConfigureBuiltin(Component c, Doc d)
        {
            try
            {
                string en = d.Get("m_Enabled");
                var cam = c as Camera;
                if (cam != null)
                {
                    cam.enabled = B(en);
                    if (d.Has("m_ClearFlags")) { int v; if (int.TryParse(d.Get("m_ClearFlags"), out v)) cam.clearFlags = (CameraClearFlags)v; }
                    if (d.Has("m_BackGroundColor")) { string r = d.Get("m_BackGroundColor"); cam.backgroundColor = new Color(Num(r, "r", 0f), Num(r, "g", 0f), Num(r, "b", 0f), Num(r, "a", 1f)); }
                    if (d.Has("m_CullingMask")) cam.cullingMask = (int)Num(d.Get("m_CullingMask"), "m_Bits", -1f);
                    if (d.Has("m_FieldOfView")) cam.fieldOfView = Num(d.Get("m_FieldOfView"), "x", 60f) > 0 ? Num(d.Get("m_FieldOfView"), "x", 60f) : Num(d.Get("m_FieldOfView"), "value", 60f);
                    if (d.Has("m_NearClipPlane")) cam.nearClipPlane = F(d.Get("m_NearClipPlane"), 0.3f);
                    if (d.Has("m_FarClipPlane")) cam.farClipPlane = F(d.Get("m_FarClipPlane"), 1000f);
                    if (d.Has("m_Orthographic")) cam.orthographic = B(d.Get("m_Orthographic"));
                    if (d.Has("m_OrthographicSize")) cam.orthographicSize = F(d.Get("m_OrthographicSize"), 5f);
                    if (d.Has("m_Depth")) cam.depth = F(d.Get("m_Depth"), 0f);
                    return;
                }
                var light = c as Light;
                if (light != null)
                {
                    light.enabled = B(en);
                    if (d.Has("m_Color")) { string r = d.Get("m_Color"); light.color = new Color(Num(r, "r", 1f), Num(r, "g", 1f), Num(r, "b", 1f), Num(r, "a", 1f)); }
                    if (d.Has("m_Intensity")) light.intensity = F(d.Get("m_Intensity"), 1f);
                    if (d.Has("m_Range")) light.range = F(d.Get("m_Range"), 10f);
                    if (d.Has("m_Type")) { int v; if (int.TryParse(d.Get("m_Type"), out v)) light.type = (LightType)v; }
                    return;
                }
                var canvas = c as Canvas;
                if (canvas != null)
                {
                    canvas.enabled = B(en);
                    if (d.Has("m_RenderMode")) { int v; if (int.TryParse(d.Get("m_RenderMode"), out v)) canvas.renderMode = (RenderMode)v; }
                    if (d.Has("m_ScaleFactor")) canvas.scaleFactor = F(d.Get("m_ScaleFactor"), 1f);
                    if (d.Has("m_SortingOrder")) { int v; if (int.TryParse(d.Get("m_SortingOrder"), out v)) canvas.sortingOrder = v; }
                    return;
                }
                var cg = c as CanvasGroup;
                if (cg != null)
                {
                    if (d.Has("m_Alpha")) cg.alpha = F(d.Get("m_Alpha"), 1f);
                    if (d.Has("m_Interactable")) cg.interactable = B(d.Get("m_Interactable"));
                    if (d.Has("m_BlocksRaycasts")) cg.blocksRaycasts = B(d.Get("m_BlocksRaycasts"));
                    return;
                }
                var sr = c as SpriteRenderer;
                if (sr != null)
                {
                    sr.enabled = B(en);
                    if (d.Has("m_SortingOrder")) { int v; if (int.TryParse(d.Get("m_SortingOrder"), out v)) sr.sortingOrder = v; }
                    if (d.Has("m_Color")) { string r = d.Get("m_Color"); sr.color = new Color(Num(r, "r", 1f), Num(r, "g", 1f), Num(r, "b", 1f), Num(r, "a", 1f)); }
                    return;
                }
                var src = c as AudioSource;
                if (src != null)
                {
                    src.enabled = B(en);
                    if (d.Has("m_Volume")) src.volume = F(d.Get("m_Volume"), 1f);
                    if (d.Has("m_Pitch")) src.pitch = F(d.Get("m_Pitch"), 1f);
                    if (d.Has("m_Loop")) src.loop = B(d.Get("m_Loop"));
                    if (d.Has("m_PlayOnAwake")) src.playOnAwake = B(d.Get("m_PlayOnAwake"));
                    return;
                }
                var bc = c as Behaviour;
                if (bc != null) bc.enabled = B(en);
            }
            catch { }
        }

        private static float F(string raw, float def)
        {
            float v; return float.TryParse(raw == null ? "" : raw.Trim(), NumberStyles.Float, CultureInfo.InvariantCulture, out v) ? v : def;
        }
    }
}
`

type playerdataResult struct {
	Template      string   `json:"template"`
	ProductName   string   `json:"product_name"`
	CompanyName   string   `json:"company_name"`
	DataFiles     int      `json:"data_files"`
	DataBytes     int64    `json:"data_bytes"`
	EngineDLLs    int      `json:"engine_dlls"`
	BCLDLLs       int      `json:"bcl_dlls"`
	PluginDLLs    []string `json:"plugin_dlls"`
	SceneSource   string   `json:"scene_source"`
	SceneBake     *sceneBakeResult `json:"scene_bake,omitempty"`
	ReadyToBoot   bool     `json:"ready_to_boot"`
	Note          string   `json:"note"`
}

// isBCLName 判定参考构建 Managed 里的 BCL 程序集（沿用 Unity Mono 播放器默认打包名单）
func isBCLName(n string) bool {
	l := strings.ToLower(n)
	if l == "mscorlib.dll" || l == "netstandard.dll" || l == "microsoft.csharp.dll" ||
		l == "accessibility.dll" || l == "custommarshalers.dll" {
		return true
	}
	if strings.HasPrefix(l, "system.") || strings.HasPrefix(l, "system.dll") || strings.HasPrefix(l, "mono.") || strings.HasPrefix(l, "i18n") {
		return true
	}
	return false
}

// transplantPlayerdata：以参考构建（同 Unity 版本、Mono 后端）的序列化数据为骨架，换入本工程的身份、程序集与插件。
func transplantPlayerdata(r *runtimeInfo, project, outDir, compiledDir, tplDir string, a *assembleResult) (*playerdataResult, error) {
	pd := &playerdataResult{Template: tplDir}
	useSeed := tplDir == "" || tplDir == "@seed"
	if useSeed {
		pd.Template = "(内嵌 playerdata 骨架)"
	} else if abs, err := filepath.Abs(tplDir); err == nil {
		pd.Template = abs
		tplDir = abs
	}
	if !useSeed {
		if _, err := os.Stat(filepath.Join(tplDir, "globalgamemanagers")); err != nil {
			return nil, fmt.Errorf("playerdata 模板 %s 含缺少 globalgamemanagers，不像 Unity 播放器的 _Data 目录", tplDir)
		}
	}
	tplManaged := filepath.Join(tplDir, "Managed")
	if useSeed {
		// 无外部模板：引擎模块 DLL 取自运行时自带的 Linux 播放器模板 Data/Managed（与播放器原生层匹配的 player 版模块）
		tplManaged = filepath.Join(r.linux64Template(), "Data", "Managed")
	} else if st, err := os.Stat(tplManaged); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("playerdata 模板缺少 Managed/ 目录")
	}
	pi, err := scanProject(project)
	if err != nil {
		return nil, err
	}
	product := sanitizeName(pi.ProductName)
	dataDir := filepath.Join(outDir, product+"_Data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}

	// 1) 参考构建的序列化数据（跳过 Managed/MonoBleedingEdge/Plugins/UnitySubsystems 以及两份生成型清单）
	skipTop := map[string]bool{
		"Managed": true, "MonoBleedingEdge": true, "Plugins": true, "UnitySubsystems": true,
		"RuntimeInitializeOnLoads.json": true, "ScriptingAssemblies.json": true,
		"app.info": true, "boot.config": true,
	}
	firstScene := ""
	if useSeed {
		if err := materializePlayerdataSeeds(dataDir); err != nil {
			return nil, err
		}
		pd.DataFiles += 3
		pd.DataBytes += int64(len(seedGlobalGameManagers) + len(seedGlobalGameManagersAssets) + len(seedGlobalGameManagersAssetsResS))
		firstScene = "level0"
	} else {
		err = filepath.WalkDir(tplDir, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			rel := mustRel(tplDir, path)
			if rel == "." {
				return nil
			}
			parts := splitRel(rel)
			if skipTop[parts[0]] {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			n, cerr := copyFile(path, filepath.Join(dataDir, rel), 0o644)
			if cerr != nil {
				return cerr
			}
			pd.DataFiles++
			pd.DataBytes += n
			if firstScene == "" && (strings.HasPrefix(parts[0], "level") && !strings.Contains(parts[0], ".")) {
				firstScene = filepath.Base(path)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	pd.SceneSource = firstScene

	// 2) Managed：参考构建的引擎模块 + BCL；本工程的 Assembly-CSharp + 托管插件
	managedDir := filepath.Join(dataDir, "Managed")
	_ = os.RemoveAll(managedDir)
	if err := os.MkdirAll(managedDir, 0o755); err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(tplManaged)
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".dll") {
			continue
		}
		n := e.Name()
		switch {
		case strings.HasPrefix(n, "UnityEngine"):
			if _, err := copyFile(filepath.Join(tplManaged, n), filepath.Join(managedDir, n), 0o644); err != nil {
				return nil, err
			}
			pd.EngineDLLs++
		case isBCLName(n):
			// 优先用运行时自带的 Linux 版 BCL（unityjit-linux，含 Facades 外观程序集）。
			// 参考构建若来自 Windows，其 BCL 会把 Console 初始化指向 Kernel32；找不到时回退模板。
			bclRoot := filepath.Join(r.Data, "MonoBleedingEdge", "lib", "mono", "unityjit-linux")
			src := ""
			for _, c := range []string{filepath.Join(bclRoot, n), filepath.Join(bclRoot, "Facades", n), filepath.Join(tplManaged, n)} {
				if st, serr := os.Stat(c); serr == nil && !st.IsDir() {
					src = c
					break
				}
			}
			if src == "" {
				continue
			}
			if _, err := copyFile(src, filepath.Join(managedDir, n), 0o644); err != nil {
				return nil, err
			}
			pd.BCLDLLs++
		}
	}
	if useSeed {
		// 无模板时 BCL 全量取自运行时 unityjit-linux（模板路径下由模板 Managed 已带同名文件）
		bclRoot := filepath.Join(r.Data, "MonoBleedingEdge", "lib", "mono", "unityjit-linux")
		if ents2, err2 := os.ReadDir(bclRoot); err2 == nil {
			for _, e2 := range ents2 {
				if e2.IsDir() || !strings.HasSuffix(strings.ToLower(e2.Name()), ".dll") || !isBCLName(e2.Name()) {
					continue
				}
				if _, serr := os.Stat(filepath.Join(managedDir, e2.Name())); serr == nil {
					continue
				}
				if _, cerr := copyFile(filepath.Join(bclRoot, e2.Name()), filepath.Join(managedDir, e2.Name()), 0o644); cerr == nil {
					pd.BCLDLLs++
				}
			}
		}
		// netstandard 外观程序集（CoreModule 等引用 netstandard 2.1）
		for _, fac := range []string{"netstandard.dll", "System.Runtime.dll"} {
			if _, serr := os.Stat(filepath.Join(managedDir, fac)); serr != nil {
				if _, cerr := copyFile(filepath.Join(bclRoot, "Facades", fac), filepath.Join(managedDir, fac), 0o644); cerr == nil {
					pd.BCLDLLs++
				}
			}
		}
	}
	playerAsm := filepath.Join(compiledDir, "Assembly-CSharp.dll")
	if _, err := os.Stat(playerAsm); err != nil {
		return nil, fmt.Errorf("缺少已编译的玩家程序集 %s", playerAsm)
	}
	if _, err := copyFile(playerAsm, filepath.Join(managedDir, "Assembly-CSharp.dll"), 0o644); err != nil {
		return nil, err
	}
	if flagEditor {
		ed := filepath.Join(compiledDir, "Assembly-CSharp-Editor.dll")
		if _, err := os.Stat(ed); err == nil {
			_, _ = copyFile(ed, filepath.Join(managedDir, "Assembly-CSharp-Editor.dll"), 0o644)
		}
	}
	assets := filepath.Join(project, "Assets")
	_ = filepath.WalkDir(assets, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(d.Name()), ".dll") || !isManagedDLL(path) {
			return nil
		}
		rel := mustRel(assets, path)
		if isEditorPath(rel) || isPlatformSkipped(rel) {
			return nil
		}
		if _, cerr := copyFile(path, filepath.Join(managedDir, filepath.Base(path)), 0o644); cerr == nil {
			pd.PluginDLLs = append(pd.PluginDLLs, filepath.Base(path))
		}
		return nil
	})
	sort.Strings(pd.PluginDLLs)

	// 3) ScriptingAssemblies.json（UnityEngine.dll 在前，引擎模块 type=2，其余 type=16）
	allEnts, _ := os.ReadDir(managedDir)
	eng := []string{}
	other := []string{}
	for _, e := range allEnts {
		if strings.HasSuffix(strings.ToLower(e.Name()), ".dll") {
			if strings.HasPrefix(e.Name(), "UnityEngine") {
				eng = append(eng, e.Name())
			} else {
				other = append(other, e.Name())
			}
		}
	}
	sort.Strings(eng)
	sort.Strings(other)
	order := []string{}
	for _, n := range eng {
		if n == "UnityEngine.dll" {
			order = append(order, n)
		}
	}
	for _, n := range eng {
		if n != "UnityEngine.dll" {
			order = append(order, n)
		}
	}
	order = append(order, other...)
	sTypes := make([]int, len(order))
	for i, n := range order {
		if strings.HasPrefix(n, "UnityEngine") {
			sTypes[i] = 2
		} else {
			sTypes[i] = 16
		}
	}
	sa, _ := json.Marshal(map[string]any{"names": order, "types": sTypes})
	_ = os.WriteFile(filepath.Join(dataDir, "ScriptingAssemblies.json"), sa, 0o644)

	// 4) RuntimeInitializeOnLoads.json：只挂注入的 bootstrap（它再调度用户自己的标注方法）
	ril := `{"root":[{"assemblyName":"Assembly-CSharp","nameSpace":"Obuild","className":"Bootstrap","methodName":"Run","loadTypes":2,"isUnityClass":false}]}`
	_ = os.WriteFile(filepath.Join(dataDir, "RuntimeInitializeOnLoads.json"), []byte(ril), 0o644)

	// 5) app.info 与 boot.config
	_ = os.WriteFile(filepath.Join(dataDir, "app.info"), []byte(pi.CompanyName+"\n"+product+"\n"), 0o644)
	g := a
	if g == nil {
		g = &assembleResult{Missing: []string{}}
	}
	if _, err := os.Stat(filepath.Join(dataDir, "boot.config")); err != nil {
		boot := fmt.Sprintf("wait-for-native-debugger=0\nhdr-display-enabled=0\ngc-max-time-slice=3\nbuild-guid=%08x%08x\n", time.Now().UnixNano()&0xffffffff, 0x0b01d0b1)
		_ = os.WriteFile(filepath.Join(dataDir, "boot.config"), []byte(boot), 0o644)
	}

	// 6) 场景烘焙：优先原生 SerializedFile（levelN + sharedassets0.assets 从零写出）；含未支持组件时回退到 .obplan 运行时重建
	nativeDone := false
	nativeFallbackReason := ""
	if len(pi.Scenes) > 0 {
		guidMap := buildScriptGuidMap(project)
		nres, nerr := tryNativeScenes(project, dataDir, compiledDir, r, pi.Scenes, guidMap)
		if nerr != nil {
			nativeFallbackReason = nerr.Error()
			fmt.Printf("  [原生场景] 跳过: %v\n", nerr)
		} else if nres != nil && !nres.Done {
			reason := ""
			for _, sc := range nres.Scenes {
				if !sc.Supported {
					reason = sc.Scene + ": " + sc.Reason
					break
				}
			}
			nativeFallbackReason = reason
			fmt.Printf("  [原生场景] 有场景超出原生写入器范围（%s）→ 回退到 .obplan 模式\n", reason)
		} else if nres != nil && nres.Done {
			scenePaths := make([]string, 0, len(nres.Scenes))
			for _, sc := range nres.Scenes {
				scenePaths = append(scenePaths, sc.Scene)
			}
			// 场景表（globalgamemanagers 的 BuildSettings）写入同样的场景列表
			relPaths := sceneRelPaths(project, pi.Scenes)
			old, perr := patchGlobalGamemanagers(filepath.Join(dataDir, "globalgamemanagers"), relPaths)
			if perr != nil {
				nativeFallbackReason = "场景表改写失败: " + perr.Error()
				fmt.Printf("  [原生场景] 场景表改写失败: %v → 回退\n", perr)
			} else {
				nativeDone = true
				bake := &sceneBakeResult{Native: true, NativeDetail: nres.Scenes, Scenes: relPaths, TemplateTable: old}
				for _, sc := range nres.Scenes {
					bake.GameObjects += sc.GameObjects
					bake.Transforms += sc.Transforms
					bake.MonoBehaviours += sc.MonoBehaviours
				}
				pd.SceneBake = bake
				fmt.Printf("  原生场景写入: %d 个 → %s/level0..level%d（SerializedFile v22，无 TypeTree）+ sharedassets0.assets\n", len(nres.Scenes), dataDir, len(nres.Scenes)-1)
				for i, sc := range nres.Scenes {
					fmt.Printf("    level%d %-12s 对象 %d（GameObject %d / Transform+RectTransform %d / MonoBehaviour %d），MonoScript %d\n",
						i, sc.Scene, sc.Objects, sc.GameObjects, sc.Transforms, sc.MonoBehaviours, sc.Scripts)
				}
				fmt.Printf("  场景表改写: %v → %s\n", old, strings.Join(relPaths, ", "))
				if nres.AssetStats != "" {
					fmt.Printf("  资产烘焙: %s → sharedassets1.assets（SerializedFile v22）+ sharedassets1.assets.resS\n", nres.AssetStats)
				}
			}
		}
	}
	if len(pi.Scenes) > 0 && !nativeDone {
		bake, berr := bakeScenes(project, dataDir, pi.Scenes)
		if berr != nil {
			fmt.Printf("  [场景烘焙] 失败: %v（回退：使用模板场景）\n", berr)
		} else if len(bake.Scenes) > 0 {
			bake.NativeReason = nativeFallbackReason
			pd.SceneBake = bake
			fmt.Printf("  场景计划: %d 个 → %s/obuild-scenes/*.obplan（GameObject %d，Transform %d，MonoBehaviour %d，脚本解析 %d/%d，预制体对象跳过 %d）\n",
				len(bake.Scenes), dataDir, bake.GameObjects, bake.Transforms, bake.MonoBehaviours, bake.ScriptsResolved, bake.ScriptsResolved+bake.ScriptsUnknown, bake.PrefabsSkipped)
			fmt.Printf("  场景表改写: %v → %s\n", bake.TemplateTable, strings.Join(bake.Scenes, ", "))
			fmt.Printf("  SceneBootstrap: 场景加载后清空占位 level，按 .obplan 重建 GameObject 层级 / 内建组件 / MonoBehaviour 字段\n")
		}
	}

	// 6.5) PlayerSettings(129)：写入本工程的 companyName / productName / bundleVersion（Application.version 来源）
	{
		ver := pi.BundleVersion
		if ver == "" {
			ver = "1.0"
		}
		pat := map[string]string{"companyName": pi.CompanyName, "productName": pi.ProductName, "bundleVersion": ver}
		if perr := patchGpmStrings(filepath.Join(dataDir, "globalgamemanagers"), 129, 1, pat); perr != nil {
			fmt.Printf("  [PlayerSettings] 改写失败: %v\n", perr)
		} else {
			fmt.Printf("  [PlayerSettings] companyName=%q productName=%q bundleVersion=%q → globalgamemanagers\n", pi.CompanyName, pi.ProductName, ver)
		}
	}
	// 6.6) 用 ProjectSettings/*.asset 重新生成 globalgamemanagers 的引擎级设置对象
	{
		done, failed := rebuildGpmSettings(filepath.Join(dataDir, "globalgamemanagers"), project)
		if len(done) > 0 || len(failed) > 0 {
			fmt.Printf("  [ProjectSettings] 重生成 %d 项: %s\n", len(done), strings.Join(done, ", "))
			for _, f := range failed {
				fmt.Printf("  [ProjectSettings] 保留骨架默认（%s）\n", f)
			}
		}
	}
	pd.ProductName = product
	pd.CompanyName = pi.CompanyName
	pd.ReadyToBoot = true
	if nativeDone {
		pd.Note = "场景由 obuild 原生写入为 SerializedFile（levelN + sharedassets0.assets，引擎直接加载，无需运行时重建）。"
	} else {
		pd.Note = "场景由 SceneBootstrap 运行时按 .obplan 重建（Unity YAML → 对象/字段）；参考构建（" + firstScene + "）仅作占位与网格/着色器等资产后备。原因: " + nativeFallbackReason
	}
	if a != nil {
		a.Missing = nil
		a.ReadyToBoot = true
	}
	fmt.Printf("  模板: %s\n", pd.Template)
	fmt.Printf("  数据文件: %d 个 (%.1f MB)，引擎模块 %d，BCL %d，本工程程序集 + 插件 %d\n",
		pd.DataFiles+3, float64(pd.DataBytes)/1e6, pd.EngineDLLs, pd.BCLDLLs, len(pd.PluginDLLs)+1)
	fmt.Printf("  RuntimeInitializeOnLoads.json → Obuild.Bootstrap.Run（反射调度本工程 [RuntimeInitializeOnLoadMethod]）\n")
	fmt.Printf("  %s\n", pd.Note)
	return pd, nil
}
