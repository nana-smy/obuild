// shader_probe.go — `obuild shaderprobe`：用 UnityShaderCompiler 编译单个 .shader 里的
// 一个程序块（CGPROGRAM/HLSLPROGRAM），用于验证不启动编辑器也能拿到真实编译结果。
package main

import (
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	flagShaderMaskSet  = false
	flagShaderPlatform = 15
	flagShaderLang     = -1
	flagShaderMask     = 0
	flagShaderProgram  = 0
	flagShaderOut      = ""
)

type shaderBlock struct {
	Path       string
	ShaderName string
	PassName   string
	Source     string
	Pragmas    []string
	Language   int // 0 = CGPROGRAM，1 = HLSLPROGRAM
}

var probeShaderNameRe = regexp.MustCompile(`(?m)^\s*Shader\s+"([^"]+)"`)

// extractShaderBlock 从一份 .shader 里取出第一个 CGPROGRAM/HLSLPROGRAM 程序块（含单行压缩写法）。
func extractShaderBlock(path string) (*shaderBlock, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text := string(raw)
	blk := &shaderBlock{Path: path}
	if m := probeShaderNameRe.FindStringSubmatch(text); m != nil {
		blk.ShaderName = m[1]
	} else {
		blk.ShaderName = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	passNameRe := regexp.MustCompile(`(?m)^\s*Name\s+"([^"]+)"`)
	if m := passNameRe.FindStringSubmatch(text); m != nil {
		blk.PassName = m[1]
	} else {
		blk.PassName = "Pass"
	}
	// CGINCLUDE 块是 Shader 级公共代码，会拼接到每个程序块之前
	cgIncludeRe := regexp.MustCompile(`(?is)\bCGINCLUDE\b(.*?)\bENDCG\b`)
	var includes []string
	for _, m := range cgIncludeRe.FindAllStringSubmatch(text, -1) {
		includes = append(includes, m[1])
	}
	progRe := regexp.MustCompile(`(?is)\b(CGPROGRAM|HLSLPROGRAM)\b(.*?)\b(ENDCG|ENDHLSL)\b`)
	m := progRe.FindStringSubmatch(text)
	if m == nil {
		return nil, fmt.Errorf("%s 中未找到 CGPROGRAM/HLSLPROGRAM 程序块", path)
	}
	body := m[2]
	if strings.EqualFold(m[1], "HLSLPROGRAM") {
		blk.Language = 1
	}
	var src []string
	for _, inc := range includes {
		src = append(src, inc)
	}
	src = append(src, body)
	blk.Source = strings.Join(src, "\n")
	pragmaRe := regexp.MustCompile(`(?m)#pragma[^\r\n]*`)
	for _, pm := range pragmaRe.FindAllString(blk.Source, -1) {
		blk.Pragmas = append(blk.Pragmas, strings.TrimSpace(pm))
	}
	return blk, nil
}

// init 让 `obuild shaderprobe ...` 在 main 的 switch 之前直接生效，
// 这样新增 shader 能力不需要改动 main.go。
func init() {
	if len(os.Args) < 2 || os.Args[1] != "shaderprobe" {
		return
	}
	var pos []string
	args := os.Args[2:]
	for i := 0; i < len(args); i++ {
		a := args[i]
		val := func() string {
			if i+1 < len(args) {
				i++
				return args[i]
			}
			return ""
		}
		switch {
		case a == "--runtime":
			flagRuntime = val()
		case strings.HasPrefix(a, "--runtime="):
			flagRuntime = strings.TrimPrefix(a, "--runtime=")
		case a == "--platform":
			flagShaderPlatform, _ = strconv.Atoi(val())
		case a == "--language":
			flagShaderLang, _ = strconv.Atoi(val())
		case a == "--mask":
			flagShaderMask, _ = strconv.Atoi(val())
			flagShaderMaskSet = true
		case a == "--program":
			flagShaderProgram, _ = strconv.Atoi(val())
		case a == "--sout":
			flagShaderOut = val()
		case strings.HasPrefix(a, "--sout="):
			flagShaderOut = strings.TrimPrefix(a, "--sout=")
		case strings.HasPrefix(a, "--"):
			// 其余选项交给通用解析器忽略
		default:
			pos = append(pos, a)
		}
	}
	if err := cmdShaderProbe(pos); err != nil {
		fmt.Fprintf(os.Stderr, "obuild: %v\n", err)
		os.Exit(4)
	}
	os.Exit(0)
}

func cmdShaderProbe(pos []string) error {
	if len(pos) < 1 {
		return fmt.Errorf("用法: obuild shaderprobe <file.shader> --runtime DIR [--platform N] [--language N] [--mask N] [--out FILE]")
	}
	path := pos[0]
	blk, err := extractShaderBlock(path)
	if err != nil {
		return err
	}
	rt, err := findRuntime()
	if err != nil {
		return err
	}
	dataDir := rt.Data
	projectDir := filepath.Dir(path)

	lang := flagShaderLang
	if lang < 0 {
		// Unity 的 m_Language：CG=0，HLSL=3
		if blk.Language == 1 {
			lang = 3
		} else {
			lang = 0
		}
	}
	// 按 pragma 推断阶段掩码（Unity 的 m_ProgramMask：vertex=2，fragment=4，齐备为 6）
	mask := flagShaderMask
	if !flagShaderMaskSet {
		mask = 0
		if strings.Contains(blk.Source, "#pragma vertex") {
			mask |= 2
		}
		if strings.Contains(blk.Source, "#pragma fragment") {
			mask |= 4
		}
		if mask == 0 {
			mask = 6
		}
	}

	fmt.Printf("[shaderprobe] %s\n  shader=%q pass=%q language=%d (0=CG,3=HLSL)\n  pragmas=%v\n  source=%d 字节\n",
		path, blk.ShaderName, blk.PassName, lang, blk.Pragmas, len(blk.Source))

	sc, err := startShaderCompiler(dataDir, projectDir, os.TempDir(), 20*time.Second)
	if err != nil {
		return err
	}
	defer sc.Close()
	fmt.Printf("[shaderprobe] 协议版本 %#x，能力表 %d 项，前 4 项: %v\n", sc.protocol, len(sc.Capabilities), sc.Capabilities[:4])

	req := &shaderSnippetRequest{
		Source:         []byte(blk.Source),
		AssetDirectory: "Assets",
		AssetName:      filepath.Base(path),
		ShaderName:     blk.ShaderName,
		PassName:       blk.PassName,
		BuildTarget:    24, // Linux standalone
		Language:       int32(lang),
		Program:        int32(flagShaderProgram),
		Platform:       uint32(flagShaderPlatform),
		ProgramMask:    uint32(mask),
		StartLine:      1,
		Toolchain:      1,
	}
	// 平台基础定义（桌面 OpenGL Core / Vulkan）
	switch flagShaderPlatform {
	case 15:
		req.Enabled = append(req.Enabled, "SHADER_API_DESKTOP", "SHADER_API_GLCORE")
	case 18:
		req.Enabled = append(req.Enabled, "SHADER_API_DESKTOP", "SHADER_API_VULKAN")
	}
	t0 := time.Now()
	rep, err := sc.Compile(req)
	if err != nil {
		return err
	}
	fmt.Printf("[shaderprobe] 编译耗时 %v，compiled=%v，program_type=%d，程序 %d 字节，反射行 %d 条\n",
		time.Since(t0), rep.Compiled, rep.ProgramType, len(rep.Program), len(rep.Lines))
	for i, ln := range rep.Lines {
		if i >= 40 {
			fmt.Printf("  ...（其余 %d 行省略）\n", len(rep.Lines)-i)
			break
		}
		fmt.Printf("  | %s\n", string(ln))
	}
	if len(rep.Program) > 0 {
		n := len(rep.Program)
		if n > 32 {
			n = 32
		}
		fmt.Printf("  程序头: %s\n", hex.EncodeToString(rep.Program[:n]))
		if flagShaderOut != "" {
			if err := os.WriteFile(flagShaderOut, rep.Program, 0o644); err != nil {
				return err
			}
			fmt.Printf("  已写入 %s\n", flagShaderOut)
		}
	}
	if !rep.Compiled {
		return fmt.Errorf("shader 编译未通过")
	}
	return nil
}