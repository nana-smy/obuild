// shader_lab.go — ShaderLab 源码解析器（Properties / SubShader / Pass / 状态指令 / 程序块 / 关键字）。
// 只解析 obuild 生成 Shader(48) 所需的字段，不依赖 Unity 编辑器。
package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

type labFloat struct {
	Name string // 常量时为 "<noninit>"，属性引用时为属性名
	Val  float32
}

func labConst(v float32) labFloat { return labFloat{Name: "<noninit>", Val: v} }

type labBlend struct {
	Src, Dst, SrcAlpha, DstAlpha labFloat
	Op, OpAlpha                 labFloat
	ColMask                     labFloat
}

type labTag struct{ K, V string }

type labState struct {
	Tags          []labTag
	LOD           int
	Culling       labFloat
	ZTest         labFloat
	ZWrite        labFloat
	ZClip         labFloat
	AlphaToMask   labFloat
	OffsetFactor  labFloat
	OffsetUnits   labFloat
	StencilRef    labFloat
	StencilRead   labFloat
	StencilWrite  labFloat
	StComp        labFloat
	StPass        labFloat
	StFail        labFloat
	StZFail       labFloat
	FrontComp     labFloat
	FrontPass     labFloat
	FrontFail     labFloat
	FrontZFail    labFloat
	BackComp      labFloat
	BackPass      labFloat
	BackFail      labFloat
	BackZFail     labFloat
	SeparateBlend bool
	Blend         [8]labBlend
	Lighting      int
	FogMode       int
	Name          string
}

func defaultLabBlend() labBlend {
	return labBlend{
		Src: labConst(1), Dst: labConst(0), SrcAlpha: labConst(1), DstAlpha: labConst(0),
		Op: labConst(0), OpAlpha: labConst(0), ColMask: labConst(15),
	}
}

func defaultLabState() labState {
	st := labState{
		Culling: labConst(2), ZTest: labConst(4), ZWrite: labConst(1), ZClip: labConst(1),
		AlphaToMask: labConst(0), OffsetFactor: labConst(0), OffsetUnits: labConst(0),
		StencilRef: labConst(0), StencilRead: labConst(255), StencilWrite: labConst(255),
		StComp: labConst(8), StPass: labConst(0), StFail: labConst(0), StZFail: labConst(0),
		FrontComp: labConst(8), FrontPass: labConst(0), FrontFail: labConst(0), FrontZFail: labConst(0),
		BackComp: labConst(8), BackPass: labConst(0), BackFail: labConst(0), BackZFail: labConst(0),
		Lighting: 1, FogMode: 0,
	}
	for i := range st.Blend {
		st.Blend[i] = defaultLabBlend()
	}
	return st
}

type labProp struct {
	Name    string
	Desc    string
	Type    int // 0 Color,1 Vector,2 Float,3 Range,4 Texture,5 Int
	Flags   uint32
	Def     [4]float32
	TexName string
	TexDim  int
}

type labKwGroup struct {
	Local    bool
	Feature  bool     // shader_feature(_local)
	Keywords []string // 不含默认空选项
}

type labProgram struct {
	Language int // 0 = CGPROGRAM, 3 = HLSLPROGRAM
	Source   string
	KW       []labKwGroup
}

type labPass struct {
	Name   string
	State  labState
	Progs  []labProgram
	Tags   []labTag
}

type labSubShader struct {
	State labState
	Tags  []labTag
	LOD   int
	Pass  []labPass
}

type labShader struct {
	Name         string
	Props        []labProp
	PropIdx      map[string]*labProp
	SubShaders   []labSubShader
	Fallback     string
	CustomEditor string
	Keywords     []string // 全局关键字名表（首次出现顺序去重）
}

// stripShaderComments 去掉 // 与 /* */ 注释，保留字符串内容
func stripShaderComments(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	n := len(src)
	for i := 0; i < n; {
		c := src[i]
		if c == '"' {
			b.WriteByte(c)
			i++
			for i < n {
				b.WriteByte(src[i])
				if src[i] == '\\' && i+1 < n {
					i++
					b.WriteByte(src[i])
					i++
					continue
				}
				if src[i] == '"' {
					i++
					break
				}
				if src[i] == '\n' {
					i++
					break
				}
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '/' {
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '*' {
			i += 2
			for i+1 < n && !(src[i] == '*' && src[i+1] == '/') {
				if src[i] == '\n' {
					b.WriteByte('\n')
				}
				i++
			}
			if i+1 < n {
				i += 2
			}
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

// matchBrace 从 src[open]=='{' 开始找配对的 '}'（跳过字符串），返回内部内容与结尾下标
func matchBrace(src string, open int) (string, int, bool) {
	if open < 0 || open >= len(src) || src[open] != '{' {
		return "", open, false
	}
	depth := 0
	for i := open; i < len(src); i++ {
		c := src[i]
		if c == '"' {
			i++
			for i < len(src) {
				if src[i] == '\\' {
					i += 2
					continue
				}
				if src[i] == '"' {
					break
				}
				i++
			}
			continue
		}
		if c == '{' {
			depth++
		} else if c == '}' {
			depth--
			if depth == 0 {
				return src[open+1 : i], i, true
			}
		}
	}
	return "", open, false
}

var reShaderLine = regexp.MustCompile(`(?i)\bShader\s+"([^"]+)"`)
var rePropEntry = regexp.MustCompile(`(?m)((?:\[[^\]]*\]\s*)*)([A-Za-z_][A-Za-z0-9_]*)\s*\(\s*"([^"]*)"\s*,\s*([^)]*(?:\([^)]*\)[^)]*)?)\)\s*=\s*([^\r\n]*)`)
var reProgBlock = regexp.MustCompile(`(?is)\b(CGPROGRAM|HLSLPROGRAM)\b(.*?)\b(ENDCG|ENDHLSL)\b`)
var rePragma = regexp.MustCompile(`(?m)^\s*#pragma\s+([A-Za-z_][A-Za-z0-9_]*)([^\r\n]*)`)
var reTagPair = regexp.MustCompile(`"([^"]+)"\s*=\s*"([^"]*)"`)
var reIdent = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func parseShaderLab(raw string) (*labShader, error) {
	src := stripShaderComments(strings.TrimPrefix(raw, "\xef\xbb\xbf"))
	sh := &labShader{PropIdx: map[string]*labProp{}}
	m := reShaderLine.FindStringIndex(src)
	if m == nil {
		return nil, fmt.Errorf("找不到 Shader \"名称\"")
	}
	if sm := reShaderLine.FindStringSubmatch(src[m[0]:m[1]]); sm != nil {
		sh.Name = sm[1]
	}
	// 找到 Shader 的顶层 '{'
	open := strings.IndexByte(src[m[1]:], '{')
	if open < 0 {
		return nil, fmt.Errorf("Shader \"%s\" 缺少主体 {", sh.Name)
	}
	body, _, ok := matchBrace(src, m[1]+open)
	if !ok {
		return nil, fmt.Errorf("Shader \"%s\" 花括号不配对", sh.Name)
	}
	// 全局 CGINCLUDE / HLSLINCLUDE
	var includes []string
	for _, re := range []*regexp.Regexp{
		regexp.MustCompile(`(?is)\bCGINCLUDE\b(.*?)\bENDCG\b`),
		regexp.MustCompile(`(?is)\bHLSLINCLUDE\b(.*?)\bENDHLSL\b`),
	} {
		for _, mm := range re.FindAllStringSubmatch(body, -1) {
			includes = append(includes, mm[1])
		}
		body = re.ReplaceAllString(body, " ")
	}
	// 顺序扫描顶层声明
	reTop := regexp.MustCompile(`(?m)^\s*([A-Za-z_][A-Za-z0-9_]*)`)
	pos := 0
	for pos < len(body) {
		loc := reTop.FindStringSubmatchIndex(body[pos:])
		if loc == nil {
			break
		}
		kw := body[pos+loc[2] : pos+loc[3]]
		after := pos + loc[1]
		switch strings.ToLower(kw) {
		case "properties":
			ob := strings.IndexByte(body[after:], '{')
			if ob < 0 {
				pos = after
				continue
			}
			inner, end, ok := matchBrace(body, after+ob)
			if !ok {
				pos = after
				continue
			}
			parseLabProperties(inner, sh)
			pos = end + 1
		case "subshader":
			ob := strings.IndexByte(body[after:], '{')
			if ob < 0 || strings.TrimSpace(body[after:after+ob]) != "" {
				// SubShader 与 { 之间只允许空白（否则可能是别的词）
				pos = after
				continue
			}
			inner, end, ok := matchBrace(body, after+ob)
			if !ok {
				pos = after
				continue
			}
			ss, err := parseLabSubShader(inner, includes, sh)
			if err == nil {
				sh.SubShaders = append(sh.SubShaders, ss)
			}
			pos = end + 1
		case "fallback":
			rest := body[after:]
			nl := strings.IndexByte(rest, '\n')
			if nl >= 0 {
				rest = rest[:nl]
			}
			if q := regexp.MustCompile(`"([^"]*)"`).FindStringSubmatch(rest); q != nil {
				sh.Fallback = q[1]
			}
			pos = after + len(rest)
			if nl >= 0 {
				pos++
			}
		case "customeditor":
			rest := body[after:]
			nl := strings.IndexByte(rest, '\n')
			if nl >= 0 {
				rest = rest[:nl]
			}
			if q := regexp.MustCompile(`"([^"]*)"`).FindStringSubmatch(rest); q != nil {
				sh.CustomEditor = q[1]
			}
			pos = after + len(rest)
			if nl >= 0 {
				pos++
			}
		case "category", "dependency", "customeditorforrenderpipeline":
			if ob := strings.IndexByte(body[after:], '{'); ob >= 0 && strings.TrimSpace(body[after:after+ob]) == "" {
				if _, end, ok := matchBrace(body, after+ob); ok {
					pos = end + 1
					continue
				}
			}
			if nl := strings.IndexByte(body[after:], '\n'); nl >= 0 {
				pos = after + nl + 1
			} else {
				pos = len(body)
			}
		default:
			// 跳过未知行
			if nl := strings.IndexByte(body[after:], '\n'); nl >= 0 {
				pos = after + nl + 1
			} else {
				pos = len(body)
			}
		}
	}
	// 汇总全局关键字
	seen := map[string]bool{}
	for _, ss := range sh.SubShaders {
		for _, ps := range ss.Pass {
			for _, pr := range ps.Progs {
				for _, g := range pr.KW {
					for _, k := range g.Keywords {
						if !seen[k] {
							seen[k] = true
							sh.Keywords = append(sh.Keywords, k)
						}
					}
				}
			}
		}
	}
	if len(sh.SubShaders) == 0 {
		return nil, fmt.Errorf("Shader \"%s\" 没有可用 SubShader", sh.Name)
	}
	return sh, nil
}

func shaderPropType(t string) (typ int, minV, maxV float32, ok bool) {
	t = strings.TrimSpace(t)
	lower := strings.ToLower(t)
	switch {
	case lower == "color":
		return 0, 0, 1, true
	case lower == "vector":
		return 1, 0, 1, true
	case lower == "float":
		return 2, 0, 0, true
	case lower == "int" || lower == "integer":
		return 5, 0, 0, true
	case strings.HasPrefix(lower, "range"):
		if m := regexp.MustCompile(`range\s*\(([^,]+),([^)]+)\)`).FindStringSubmatch(lower); m != nil {
			a, _ := strconv.ParseFloat(strings.TrimSpace(m[1]), 32)
			b, _ := strconv.ParseFloat(strings.TrimSpace(m[2]), 32)
			return 3, float32(a), float32(b), true
		}
		return 3, 0, 1, true
	case strings.HasPrefix(lower, "2d"):
		if lower == "2darray" {
			return 4, 0, 0, true
		}
		return 4, 2, 2, true
	case strings.HasPrefix(lower, "3d"):
		return 4, 3, 3, true
	case strings.HasPrefix(lower, "cube"):
		if lower == "cubearray" {
			return 4, 6, 6, true
		}
		return 4, 4, 4, true
	}
	return 0, 0, 1, false
}

func parseLabProperties(body string, sh *labShader) {
	// 按行处理，一条属性可能跨行（默认值在下一行）
	lines := strings.Split(body, "\n")
	var buf string
	flush := func(s string) {
		if strings.TrimSpace(s) == "" {
			return
		}
		m := rePropEntry.FindStringSubmatch(s)
		if m == nil {
			return
		}
		attrs, name, desc, typStr, val := m[1], m[2], m[3], m[4], strings.TrimSpace(m[5])
		p := labProp{Name: name, Desc: desc, TexDim: 1}
		var flags uint32
		for _, am := range regexp.MustCompile(`\[([^\]]*)\]`).FindAllStringSubmatch(attrs, -1) {
			a := strings.TrimSpace(am[1])
			al := strings.ToLower(a)
			switch {
			case al == "hdr":
				flags |= 16
			case al == "gamma":
				flags |= 32
			case al == "noscaleoffset":
				flags |= 4
			case al == "normal":
				flags |= 8
			case al == "maintexture":
				flags |= 128
			case al == "maincolor":
				flags |= 256
			case al == "perrendererdata":
				flags |= 2
			case al == "hideininspector":
				flags |= 1
			case al == "nonmodifiabletexturedata":
				flags |= 64
			}
		}
		p.Flags = flags
		typ, minV, maxV, ok := shaderPropType(typStr)
		if !ok {
			return
		}
		p.Type = typ
		switch typ {
		case 0, 1: // Color / Vector
			nums := regexp.MustCompile(`[-+]?[0-9]*\.?[0-9]+(?:[eE][-+]?[0-9]+)?`).FindAllString(val, -1)
			for i := 0; i < len(nums) && i < 4; i++ {
				f, _ := strconv.ParseFloat(nums[i], 32)
				p.Def[i] = float32(f)
			}
			if typ == 0 && len(nums) < 4 {
				p.Def[3] = 1
			}
		case 2, 5: // Float / Int
			nums := regexp.MustCompile(`[-+]?[0-9]*\.?[0-9]+(?:[eE][-+]?[0-9]+)?`).FindAllString(val, -1)
			if len(nums) > 0 {
				f, _ := strconv.ParseFloat(nums[0], 32)
				p.Def[0] = float32(f)
			}
		case 3: // Range: def=[default,min,max,0]
			nums := regexp.MustCompile(`[-+]?[0-9]*\.?[0-9]+(?:[eE][-+]?[0-9]+)?`).FindAllString(val, -1)
			if len(nums) > 0 {
				f, _ := strconv.ParseFloat(nums[0], 32)
				p.Def[0] = float32(f)
			}
			p.Def[1] = minV
			p.Def[2] = maxV
			p.Def[3] = 0
		case 4: // Texture
			p.TexDim = int(minV)
			if q := regexp.MustCompile(`"([^"]*)"`).FindStringSubmatch(val); q != nil {
				p.TexName = q[1]
			}
		}
		sh.Props = append(sh.Props, p)
		sh.PropIdx[p.Name] = &sh.Props[len(sh.Props)-1]
	}
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t == "" {
			continue
		}
		if buf == "" {
			buf = t
		} else {
			buf += " " + t
		}
		if rePropEntry.MatchString(buf) {
			flush(buf)
			buf = ""
		}
	}
	if buf != "" {
		flush(buf)
	}
}

// extractPrograms 从一段文本中取出 CGPROGRAM/HLSLPROGRAM 块并替换为空白（保留换行）
func extractPrograms(body string, includes []string) (string, []labProgram) {
	var progs []labProgram
	out := body
	offset := 0
	for {
		loc := reProgBlock.FindStringSubmatchIndex(out[offset:])
		if loc == nil {
			break
		}
		s := offset + loc[0]
		e := offset + loc[1]
		kind := out[offset+loc[2] : offset+loc[3]]
		inner := out[offset+loc[4] : offset+loc[5]]
		prog := labProgram{Language: 0}
		if strings.EqualFold(kind, "HLSLPROGRAM") {
			prog.Language = 3
		}
		dst := append([]string{}, includes...)
		dst = append(dst, normalizeProgSource(inner))
		prog.Source = strings.Join(dst, "\n")
		prog.KW = parsePragmaKeywords(prog.Source)
		progs = append(progs, prog)
		blank := strings.Map(func(r rune) rune {
			if r == '\n' {
				return '\n'
			}
			return ' '
		}, out[s:e])
		out = out[:s] + blank + out[e:]
		offset = s + len(blank)
	}
	return out, progs
}

func parsePragmaKeywords(src string) []labKwGroup {
	var groups []labKwGroup
	for _, m := range rePragma.FindAllStringSubmatch(src, -1) {
		dir := m[1]
		args := strings.Fields(m[2])
		g := labKwGroup{}
		switch dir {
		case "multi_compile", "shader_feature", "multi_compile_local", "shader_feature_local":
			g.Local = strings.HasSuffix(dir, "_local")
			g.Feature = strings.HasPrefix(dir, "shader_feature")
			for _, a := range args {
				if a == "_" || a == "__" || !reIdent.MatchString(a) {
					continue
				}
				g.Keywords = append(g.Keywords, a)
			}
			if len(g.Keywords) > 0 {
				groups = append(groups, g)
			}
		}
	}
	return groups
}

func parseTagBlock(body string) []labTag {
	var tags []labTag
	for _, m := range reTagPair.FindAllStringSubmatch(body, -1) {
		k := canonicalTagKey(m[1])
		tags = append(tags, labTag{k, m[2]})
	}
	return tags
}

func canonicalTagKey(k string) string {
	switch strings.ToLower(k) {
	case "queue":
		return "QUEUE"
	case "ignoreprojector":
		return "IGNOREPROJECTOR"
	case "forcenoshadowcasting":
		return "FORCENOSHADOWCASTING"
	case "disablebatching":
		return "DISABLEBATCHING"
	}
	return k
}

// parseStateDirectives 解析状态指令（不含 Pass/Tags 块以外的结构）
func parseStateDirectives(text string, st *labState, sh *labShader) {
	// 逐字符扫描：处理块级指令（Tags/Stencil/Fog）与行级指令
	i := 0
	n := len(text)
	readLine := func() string {
		start := i
		for i < n && text[i] != '\n' && text[i] != '\r' {
			i++
		}
		ln := text[start:i]
		for i < n && (text[i] == '\n' || text[i] == '\r') {
			i++
		}
		return strings.TrimSpace(ln)
	}
	for i < n {
		// 跳过空白
		for i < n && (text[i] == ' ' || text[i] == '\t' || text[i] == '\n' || text[i] == '\r') {
			i++
		}
		if i >= n {
			break
		}
		// 取一行首词
		save := i
		ln := readLine()
		if ln == "" {
			continue
		}
		fields := strings.Fields(ln)
		if len(fields) == 0 {
			continue
		}
		kw := strings.ToLower(fields[0])
		// 块级指令可能把 '{' 放在下一行
		if kw == "tags" || kw == "stencil" || kw == "fog" {
			var inner string
			rest := ""
			if idx := strings.IndexByte(ln, '{'); idx >= 0 {
				// 从原文本定位 '{' 起点（简单方式：在当前 i 之前局部重扫不划算，直接基于已读行构造）
				// 找到该 '{' 在 text 中的绝对位置
				abs := strings.Index(text[save:], "{")
				if abs >= 0 {
					in, end, ok := matchBrace(text, save+abs)
					if ok {
						inner = in
						i = end + 1
					}
				}
			} else {
				// '{' 在后续行
				ob := strings.IndexByte(text[i:], '{')
				if ob >= 0 {
					in, end, ok := matchBrace(text, i+ob)
					if ok {
						inner = in
						i = end + 1
					}
				}
			}
			_ = rest
			switch kw {
			case "tags":
				for _, t := range parseTagBlock(inner) {
					mergeTag(&st.Tags, t)
				}
			case "stencil":
				parseStencil(inner, st, sh)
			case "fog":
				parseFog(inner, st)
			}
			continue
		}
		// 行级指令
		parseStateLine(fields, st, sh)
	}
}

func mergeTag(tags *[]labTag, t labTag) {
	for i := range *tags {
		if strings.EqualFold((*tags)[i].K, t.K) {
			(*tags)[i] = t
			return
		}
	}
	*tags = append(*tags, t)
}

func parseFloatArg(tok string, def float32, sh *labShader) labFloat {
	tok = strings.TrimSpace(strings.TrimSuffix(tok, ","))
	if strings.HasPrefix(tok, "[") && strings.HasSuffix(tok, "]") {
		name := strings.TrimSpace(tok[1 : len(tok)-1])
		val := def
		if p := sh.PropIdx[name]; p != nil {
			val = p.Def[0]
		}
		return labFloat{Name: name, Val: val}
	}
	if f, err := strconv.ParseFloat(tok, 32); err == nil {
		return labConst(float32(f))
	}
	return labConst(def)
}

func parseEnumArg(tok string, table map[string]float32, def float32, sh *labShader) labFloat {
	tok = strings.Fields(strings.TrimSpace(strings.TrimSuffix(tok, ",")))[0]
	if strings.HasPrefix(tok, "[") && strings.HasSuffix(tok, "]") {
		name := strings.TrimSpace(tok[1 : len(tok)-1])
		val := def
		if p := sh.PropIdx[name]; p != nil {
			val = p.Def[0]
		}
		return labFloat{Name: name, Val: val}
	}
	if v, ok := table[strings.ToLower(tok)]; ok {
		return labConst(v)
	}
	if f, err := strconv.ParseFloat(tok, 32); err == nil {
		return labConst(float32(f))
	}
	return labConst(def)
}

var blendFactorTbl = map[string]float32{
	"zero": 0, "one": 1, "dstcolor": 2, "srccolor": 3, "oneminusdstcolor": 4,
	"srcalpha": 5, "oneminussrccolor": 6, "oneminussrccolor2": 6,
	"dstalpha": 7, "oneminusdstalpha": 8, "srcalphasaturate": 9, "oneminussrcalpha": 10,
	"oneminus": 0,
}
var blendOpTbl = map[string]float32{"add": 0, "sub": 1, "revsub": 2, "min": 3, "max": 4}
var cmpFuncTbl = map[string]float32{"disabled": 0, "off": 0, "never": 1, "less": 2, "equal": 3, "lequal": 4, "greater": 5, "notequal": 6, "gequal": 7, "always": 8}
var cullTbl = map[string]float32{"off": 0, "front": 1, "back": 2}

func parseColorMask(tok string) labFloat {
	tok = strings.TrimSpace(strings.TrimSuffix(tok, ","))
	if strings.HasPrefix(tok, "[") && strings.HasSuffix(tok, "]") {
		return labFloat{Name: strings.TrimSpace(tok[1 : len(tok)-1]), Val: 15}
	}
	if tok == "0" {
		return labConst(0)
	}
	var v float32
	for _, c := range strings.ToUpper(tok) {
		switch c {
		case 'R':
			v += 2
		case 'G':
			v += 4
		case 'B':
			v += 8
		case 'A':
			v += 1
		}
	}
	if v == 0 {
		v = 15
	}
	return labConst(v)
}

func parseStateLine(f []string, st *labState, sh *labShader) {
	kw := strings.ToLower(f[0])
	arg := func(i int) string {
		if i < len(f) {
			return f[i]
		}
		return ""
	}
	switch kw {
	case "name":
		if q := regexp.MustCompile(`"([^"]*)"`).FindStringSubmatch(strings.Join(f, " ")); q != nil {
			st.Name = q[1]
		}
	case "lod":
		if v, err := strconv.Atoi(arg(1)); err == nil {
			st.LOD = v
		}
	case "cull":
		st.Culling = parseEnumArg(arg(1), cullTbl, 2, sh)
	case "ztest":
		st.ZTest = parseEnumArg(arg(1), cmpFuncTbl, 4, sh)
	case "zwrite":
		if strings.EqualFold(arg(1), "off") {
			st.ZWrite = labConst(0)
		} else if strings.EqualFold(arg(1), "on") {
			st.ZWrite = labConst(1)
		}
	case "zclip":
		if strings.EqualFold(arg(1), "off") {
			st.ZClip = labConst(0)
		} else {
			st.ZClip = labConst(1)
		}
	case "alphatomask":
		if strings.EqualFold(arg(1), "on") {
			st.AlphaToMask = labConst(1)
		} else {
			st.AlphaToMask = labConst(0)
		}
	case "offset":
		st.OffsetFactor = parseFloatArg(arg(1), 0, sh)
		st.OffsetUnits = parseFloatArg(arg(2), 0, sh)
	case "lighting":
		if strings.EqualFold(arg(1), "off") {
			st.Lighting = 0
		} else {
			st.Lighting = 1
		}
	case "blend":
		parseBlendLine(f, st, sh)
	case "blendop":
		args := strings.Split(strings.TrimPrefix(strings.Join(f[1:], " "), ""), ",")
		st.Blend[0].Op = parseEnumArg(strings.TrimSpace(args[0]), blendOpTbl, 0, sh)
		if len(args) > 1 {
			st.Blend[0].OpAlpha = parseEnumArg(strings.TrimSpace(args[1]), blendOpTbl, 0, sh)
		} else {
			st.Blend[0].OpAlpha = st.Blend[0].Op
		}
	case "colormask":
		// ColorMask R/G/B/A/0/RGBA [index]
		idx := 0
		argstr := arg(1)
		if idxs := strings.TrimSuffix(argstr, ","); idxs != "" {
			// 若最后一个 token 是数字，视为 render target index
		}
		if len(f) >= 3 {
			if v, err := strconv.Atoi(strings.TrimSuffix(f[2], ",")); err == nil && v >= 0 && v < 8 {
				idx = v
				argstr = f[1]
			}
		}
		st.Blend[idx].ColMask = parseColorMask(argstr)
	case "separateblend":
		st.SeparateBlend = true
	}
}

func parseBlendLine(f []string, st *labState, sh *labShader) {
	// Blend [index] src dst[, srcAlpha dstAlpha]
	f = f[1:]
	if len(f) == 0 {
		st.Blend[0] = defaultLabBlend()
		return
	}
	idx := 0
	if v, err := strconv.Atoi(strings.TrimSuffix(f[0], ",")); err == nil && len(f) >= 3 {
		if v >= 0 && v < 8 {
			idx = v
			f = f[1:]
		}
	}
	rest := strings.Join(f, " ")
	parts := strings.Split(rest, ",")
	left := strings.Fields(parts[0])
	if len(left) == 1 && strings.EqualFold(left[0], "off") {
		st.Blend[idx] = defaultLabBlend()
		return
	}
	if len(left) < 2 {
		return
	}
	b := &st.Blend[idx]
	b.Src = parseEnumArg(left[0], blendFactorTbl, 1, sh)
	b.Dst = parseEnumArg(left[1], blendFactorTbl, 0, sh)
	if len(parts) > 1 {
		right := strings.Fields(parts[1])
		if len(right) >= 2 {
			b.SrcAlpha = parseEnumArg(right[0], blendFactorTbl, 1, sh)
			b.DstAlpha = parseEnumArg(right[1], blendFactorTbl, 0, sh)
		}
	} else {
		b.SrcAlpha = b.Src
		b.DstAlpha = b.Dst
	}
}

func parseStencil(body string, st *labState, sh *labShader) {
	// Front/Back 子块
	frontBlock := false
	backBlock := false
	cur := 0 // 0=通用 1=front 2=back
	i := 0
	n := len(body)
	readLine := func() string {
		start := i
		for i < n && body[i] != '\n' && body[i] != '\r' {
			i++
		}
		ln := body[start:i]
		for i < n && (body[i] == '\n' || body[i] == '\r') {
			i++
		}
		return strings.TrimSpace(ln)
	}
	for i < n {
		ln := readLine()
		if ln == "" {
			continue
		}
		fl := strings.Fields(ln)
		kw := strings.ToLower(fl[0])
		if kw == "front" || kw == "back" {
			if ob := strings.IndexByte(ln, '{'); ob >= 0 {
				// 从 body 中当前位置反查：简单扫描，若单行闭合则直接截取
				if cb := strings.IndexByte(ln[ob:], '}'); cb >= 0 {
					inner := ln[ob+1 : ob+cb]
					applyStencilPair(strings.Fields(inner), st, sh, kw == "front")
					continue
				}
			}
			if kw == "front" {
				frontBlock, backBlock, cur = true, false, 1
			} else {
				frontBlock, backBlock, cur = false, true, 2
			}
			continue
		}
		if kw == "}" {
			frontBlock, backBlock, cur = false, false, 0
			continue
		}
		applyStencilPair(fl, st, sh, false)
		if cur == 1 {
			frontBlock = true
		}
		_ = frontBlock
		_ = backBlock
	}
}

func applyStencilPair(fl []string, st *labState, sh *labShader, frontOnly bool) {
	if len(fl) < 2 {
		return
	}
	kw := strings.ToLower(fl[0])
	// 去掉尾随 '}'
	valTok := strings.TrimSuffix(fl[1], "}")
	if len(fl) >= 3 {
		valTok = strings.TrimSuffix(fl[1], ",")
	}
	isBack := false
	// Front/Back 子块目前仅支持单行形式；调用方通过 frontOnly 区分
	apply := func(dst *labFloat) { *dst = parseEnumArg(valTok, cmpFuncTbl, dst.Val, sh) }
	applyNum := func(dst *labFloat) {
		dst2 := parseFloatArg(valTok, dst.Val, sh)
		if dst2.Name == "<noninit>" {
			if v, err := strconv.ParseFloat(strings.TrimSuffix(valTok, ","), 32); err == nil {
				*dst = labConst(float32(v))
			}
		} else {
			*dst = dst2
		}
	}
	applyOp := func(dst *labFloat) { *dst = parseEnumArg(valTok, map[string]float32{"keep": 0, "zero": 1, "replace": 2, "incrsat": 3, "decrsat": 4, "invert": 5}, dst.Val, sh) }
	_ = isBack
	switch kw {
	case "ref":
		applyNum(&st.StencilRef)
	case "readmask":
		applyNum(&st.StencilRead)
	case "writemask":
		applyNum(&st.StencilWrite)
	case "comp":
		if frontOnly {
			apply(&st.FrontComp)
		} else {
			apply(&st.StComp)
		}
	case "pass":
		if frontOnly {
			applyOp(&st.FrontPass)
		} else {
			applyOp(&st.StPass)
		}
	case "fail":
		if frontOnly {
			applyOp(&st.FrontFail)
		} else {
			applyOp(&st.StFail)
		}
	case "zfail":
		if frontOnly {
			applyOp(&st.FrontZFail)
		} else {
			applyOp(&st.StZFail)
		}
	}
}

func parseFog(body string, st *labState) {
	m := regexp.MustCompile(`(?i)\bMode\s+([A-Za-z]+)`).FindStringSubmatch(body)
	if m == nil {
		return
	}
	switch strings.ToLower(m[1]) {
	case "off":
		st.FogMode = 0
	case "global":
		st.FogMode = 1
	case "linear":
		st.FogMode = 2
	case "exponential":
		st.FogMode = 3
	case "exponential2":
		st.FogMode = 4
	}
}

// splitSubShaderPasses 提取 SubShader 顶层的 Pass 块
func splitSubShaderPasses(body string) (string, []string, error) {
	var passes []string
	out := []rune(body)
	n := len(body)
	depth := 0
	i := 0
	for i < n {
		c := body[i]
		if c == '"' {
			i++
			for i < n {
				if body[i] == '\\' {
					i += 2
					continue
				}
				if body[i] == '"' {
					i++
					break
				}
				i++
			}
			continue
		}
		if c == '{' {
			depth++
			i++
			continue
		}
		if c == '}' {
			depth--
			i++
			continue
		}
		if depth == 0 && (c == 'P' || c == 'p') {
			// 检查关键字 Pass / GrabPass / UsePass
			rest := body[i:]
			if loc := regexp.MustCompile(`^(?i)(Pass|GrabPass|UsePass)\b`).FindStringIndex(rest); loc != nil {
				kw := strings.ToLower(rest[:loc[1]])
				after := i + loc[1]
				// 向后跳过空白找 '{' 或行尾
				j := after
				for j < n && (body[j] == ' ' || body[j] == '\t' || body[j] == '\r' || body[j] == '\n') {
					j++
				}
				if kw == "usepass" {
					nl := strings.IndexByte(body[after:], '\n')
					end := n
					if nl >= 0 {
						end = after + nl
					}
					for k := i; k < end && k < len(out); k++ {
						if out[k] != '\n' {
							out[k] = ' '
						}
					}
					i = end
					continue
				}
				if j < n && body[j] == '{' {
					inner, end, ok := matchBrace(body, j)
					if !ok {
						return "", nil, fmt.Errorf("Pass 花括号不配对")
					}
					if kw == "pass" {
						passes = append(passes, inner)
					}
					for k := i; k < end+1 && k < len(out); k++ {
						if out[k] != '\n' {
							out[k] = ' '
						}
					}
					i = end + 1
					continue
				}
			}
		}
		i++
	}
	return string(out), passes, nil
}

func parseLabPass(body string, includes []string, sh *labShader, base labState) (labPass, error) {
	ps := labPass{State: cloneLabState(base)}
	// Pass 级状态从子着色器状态继承（Tags 合并）
	ps.State.Tags = append([]labTag{}, base.Tags...)
	rest, progs := extractPrograms(body, includes)
	ps.Progs = progs
	parseStateDirectives(rest, &ps.State, sh)
	ps.Name = ps.State.Name
	if sh != nil {
		ps.State.Name = ""
	}
	// 保存 Pass 自有的标签（state.Tags 已含子着色器标签与 Pass 覆盖）
	ps.Tags = append(ps.Tags, ps.State.Tags...)
	return ps, nil
}

func cloneLabState(st labState) labState {
	out := st
	out.Tags = append([]labTag{}, st.Tags...)
	return out
}

func parseLabSubShader(body string, includes []string, sh *labShader) (labSubShader, error) {
	ss := labSubShader{State: defaultLabState()}
	rest, passBodies, err := splitSubShaderPasses(body)
	if err != nil {
		return ss, err
	}
	if len(passBodies) == 0 {
		// 曲面着色器写法：SubShader 内没有显式 Pass，CGPROGRAM 直接写在 SubShader 级
		rest2, progs := extractPrograms(body, includes)
		if len(progs) > 0 {
			rest = rest2
		}
		parseStateDirectives(rest, &ss.State, sh)
		ss.Tags = append(ss.Tags, ss.State.Tags...)
		ss.LOD = ss.State.LOD
		if len(progs) > 0 {
			ps := labPass{Progs: progs}
			ps.State = cloneLabState(ss.State)
			ps.State.Name = ""
			ps.Name = ss.State.Name
			ps.State.Name = ""
			ps.Tags = append(ps.Tags, ss.State.Tags...)
			ss.Pass = append(ss.Pass, ps)
		}
		return ss, nil
	}
	parseStateDirectives(rest, &ss.State, sh)
	ss.Tags = append(ss.Tags, ss.State.Tags...)
	ss.LOD = ss.State.LOD
	for _, pb := range passBodies {
		ps, err := parseLabPass(pb, includes, sh, ss.State)
		if err == nil {
			ss.Pass = append(ss.Pass, ps)
		}
	}
	return ss, nil
}


var (
	reDirSplit   = regexp.MustCompile(`(?i)[ \t\r]*(#(?:pragma|include|define|undef|if|ifdef|ifndef|else|elif|endif|line|error|warning|extension|version|target|endinput)\b)`)
	reIncludeEnd = regexp.MustCompile(`(?i)(#include\s*(?:"[^"]*"|<[^>]*>))[ \t\r]*`)
)

// normalizeProgSource：把压缩成一行的 CGPROGRAM 块恢复成标准预处理换行，便于预处理器与 pragma 识别。
func normalizeProgSource(src string) string {
	src = reDirSplit.ReplaceAllString(src, "\n$1")
	src = reIncludeEnd.ReplaceAllString(src, "$1\n")
	return src
}
