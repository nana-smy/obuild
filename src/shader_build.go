// shader_build.go — 用 UnityShaderCompiler 真实编译结果重组 Shader(48) 对象。
// 目标平台：OpenGLCore（ShaderCompilerPlatform=15，GpuProgramType=6，单程序含 VS+FS 的 GLSL 文本）。
// 序列化布局（blob 条目、参数条目、m_PlayerSubPrograms/硬件层级等）按 Unity 2022.3 的
// 逆向格式（AssetStudio/AssetRipper shader converter 与 UnityMicroEditor 协议）生成。
package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	shaderBlobVersion     = 202012090
	shaderPlatformGLCore  = 15
	shaderGpuTypeGLCore32 = 6
	shaderBuildTargetUnix = 24
	shaderHardwareTiers   = 4
	shaderMaxVariants     = 8
)

type labInput struct{ Src, Tgt int }

type reflConst struct {
	Name                                  string
	Index, ArraySize, IsMatrix, Rows, Cols int
	Type                                  int
}

type reflCB struct {
	Name   string
	Params []reflConst
}

type reflTex struct {
	Name                        string
	Index, Extra, MS, Dim       int
}

type reflBind struct {
	Name  string
	Index int
}

type reflInfo struct {
	Inputs []labInput
	CBs    []reflCB
	CBinds []reflBind
	Texs   []reflTex
}

type compiledVariant struct {
	Kws      []int
	ProgID   int
	ParamID  int
	ProgType int
}

func yScal(s string) *yVal { return &yVal{Scal: s, IsScal: true} }

func cloneY(v *yVal) *yVal {
	if v == nil {
		return nil
	}
	out := &yVal{Scal: v.Scal, IsScal: v.IsScal}
	if v.Raw != nil {
		out.Raw = append([]byte(nil), v.Raw...)
	}
	if v.Seq != nil {
		out.Seq = make([]*yVal, len(v.Seq))
		for i, e := range v.Seq {
			out.Seq[i] = cloneY(e)
		}
	}
	if v.Map != nil {
		out.Map = make(map[string]*yVal, len(v.Map))
		for k, e := range v.Map {
			out.Map[k] = cloneY(e)
		}
	}
	return out
}

func yFloatStr(v float32) string {
	if v == 0 {
		return "0"
	}
	return strconv.FormatFloat(float64(v), 'g', -1, 32)
}

func setLabFloat(node *yVal, lf labFloat) {
	if node == nil || node.Map == nil {
		return
	}
	node.Map["name"] = yScal(lf.Name)
	node.Map["val"] = yScal(yFloatStr(lf.Val))
}

func yBytesSeq(b []byte) *yVal {
	seq := make([]*yVal, len(b))
	for i, c := range b {
		seq[i] = yScal(strconv.Itoa(int(c)))
	}
	return &yVal{Seq: seq}
}

func yIntSeq(vals []int) *yVal {
	seq := make([]*yVal, len(vals))
	for i, v := range vals {
		seq[i] = yScal(strconv.Itoa(v))
	}
	return &yVal{Seq: seq}
}

func yEmptySeq() *yVal { return &yVal{Seq: []*yVal{}} }

// ---------------- 反射解析 ----------------

func parseReflection(lines [][]byte) reflInfo {
	var ri reflInfo
	for _, raw := range lines {
		line := strings.TrimSpace(string(raw))
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		atoi := func(s string) int { v, _ := strconv.Atoi(s); return v }
		switch f[0] {
		case "input:":
			if len(f) >= 3 {
				ri.Inputs = append(ri.Inputs, labInput{atoi(f[1]), atoi(f[2])})
			}
		case "cb:":
			ri.CBs = append(ri.CBs, reflCB{Name: f[1]})
		case "const:":
			if len(f) >= 8 {
				c := reflConst{
					Name: f[1], Index: atoi(f[2]), ArraySize: atoi(f[3]), IsMatrix: atoi(f[4]),
					Rows: atoi(f[5]), Cols: atoi(f[6]), Type: atoi(f[7]),
				}
				if len(ri.CBs) == 0 {
					ri.CBs = append(ri.CBs, reflCB{Name: "$Globals"})
				}
				cb := &ri.CBs[len(ri.CBs)-1]
				cb.Params = append(cb.Params, c)
			}
		case "cbbind:":
			if len(f) >= 3 {
				ri.CBinds = append(ri.CBinds, reflBind{f[1], atoi(f[2])})
			}
		case "texbind:":
			if len(f) >= 6 {
				ri.Texs = append(ri.Texs, reflTex{f[1], atoi(f[2]), atoi(f[3]), atoi(f[4]), atoi(f[5])})
			}
		}
	}
	return ri
}

func writeAlignedString(buf *[]byte, s string) {
	var l [4]byte
	binary.LittleEndian.PutUint32(l[:], uint32(len(s)))
	*buf = append(*buf, l[:]...)
	*buf = append(*buf, s...)
	for len(*buf)%4 != 0 {
		*buf = append(*buf, 0)
	}
}

func writeI32(buf *[]byte, v int) {
	var l [4]byte
	binary.LittleEndian.PutUint32(l[:], uint32(int32(v)))
	*buf = append(*buf, l[:]...)
}

func buildParamEntry(ri reflInfo) []byte {
	var buf []byte
	writeI32(&buf, shaderBlobVersion)
	// group 0 = 匿名顶层参数块，1.. = 各常量缓冲
	writeI32(&buf, 1+len(ri.CBs))
	writeAlignedString(&buf, "")
	writeI32(&buf, 0)
	writeI32(&buf, 0)
	writeI32(&buf, 0)
	for _, cb := range ri.CBs {
		writeAlignedString(&buf, cb.Name)
		size := 0
		for _, p := range cb.Params {
			elem := p.Rows * p.Cols * 4
			if elem <= 0 {
				elem = 4
			}
			cnt := p.ArraySize
			if cnt <= 0 {
				cnt = 1
			}
			end := p.Index + elem*cnt
			if end > size {
				size = end
			}
		}
		if size%16 != 0 {
			size = (size/16 + 1) * 16
		}
		writeI32(&buf, size)
		writeI32(&buf, len(cb.Params))
		for _, p := range cb.Params {
			writeAlignedString(&buf, p.Name)
			writeI32(&buf, p.Type)
			writeI32(&buf, p.Rows)
			writeI32(&buf, p.Cols)
			writeI32(&buf, p.IsMatrix)
			writeI32(&buf, p.ArraySize)
			writeI32(&buf, p.Index)
		}
		writeI32(&buf, 0) // structs
	}
	writeI32(&buf, len(ri.CBinds)+len(ri.Texs))
	for _, b := range ri.CBinds {
		writeAlignedString(&buf, b.Name)
		writeI32(&buf, 1)
		writeI32(&buf, b.Index)
		writeI32(&buf, 0)
	}
	for _, t := range ri.Texs {
		writeAlignedString(&buf, t.Name)
		writeI32(&buf, 0)
		writeI32(&buf, t.Index)
		writeI32(&buf, t.Extra)
		val := (t.Dim << 1) | (t.MS & 1)
		writeI32(&buf, val)
	}
	return buf
}

func glInputTarget(src int) int {
	if src < 4 {
		return src
	}
	return src + 1
}

func buildProgramEntry(kws []string, code []byte, ri reflInfo, progType int) []byte {
	var buf []byte
	writeI32(&buf, shaderBlobVersion)
	writeI32(&buf, progType)
	// 4 个统计字段（mask/low/high/flags）：GL 编译器无 stats 行，写 0
	writeI32(&buf, 0)
	writeI32(&buf, 0)
	writeI32(&buf, 0)
	writeI32(&buf, 0)
	writeI32(&buf, len(kws))
	for _, k := range kws {
		writeAlignedString(&buf, k)
	}
	writeI32(&buf, len(code))
	buf = append(buf, code...)
	for len(buf)%4 != 0 {
		buf = append(buf, 0)
	}
	// sourceMap：使用的顶点通道位掩码
	mask := 0
	for _, in := range ri.Inputs {
		if in.Src >= 0 && in.Src < 32 {
			mask |= 1 << uint(in.Src)
		}
	}
	writeI32(&buf, mask)
	writeI32(&buf, len(ri.Inputs))
	for _, in := range ri.Inputs {
		tgt := in.Tgt
		if tgt < 0 {
			tgt = glInputTarget(in.Src)
		}
		writeI32(&buf, in.Src)
		writeI32(&buf, tgt)
	}
	return buf
}

// ---------------- 变体组合 ----------------

func cartesian(groups [][]string, cap int) [][]string {
	out := [][]string{{}}
	for _, g := range groups {
		var next [][]string
		for _, prefix := range out {
			for _, opt := range g {
				row := append([]string{}, prefix...)
				if opt != "" {
					row = append(row, opt)
				}
				next = append(next, row)
				if len(next) > cap {
					return next[:cap]
				}
			}
		}
		out = next
	}
	return out
}

func makePassVariants(groups []labKwGroup, cap int) [][]string {
	if len(groups) == 0 {
		return [][]string{{}}
	}
	all := make([][]string, len(groups))
	var multi [][]string
	total := 1
	for i, g := range groups {
		opts := append([]string{""}, g.Keywords...)
		all[i] = opts
		total *= len(opts)
		if !g.Feature {
			multi = append(multi, opts)
		}
	}
	if total <= cap {
		return cartesian(all, cap)
	}
	if len(multi) > 0 {
		return cartesian(multi, cap)
	}
	return [][]string{{}}
}

// ---------------- 状态树 ----------------

func buildStateTree(tmpl *yVal, st labState, shaderName string) *yVal {
	node := cloneY(tmpl)
	if node == nil || node.Map == nil {
		return node
	}
	m := node.Map
	m["m_Name"] = yScal(st.Name)
	m["m_LOD"] = yScal(strconv.Itoa(st.LOD))
	m["lighting"] = yScal(strconv.Itoa(st.Lighting))
	m["fogMode"] = yScal(strconv.Itoa(st.FogMode))
	if st.SeparateBlend {
		m["rtSeparateBlend"] = yScal("1")
	} else {
		m["rtSeparateBlend"] = yScal("0")
	}
	// 稳定哈希作为 gpuProgramID
	h := uint32(2166136261)
	for i := 0; i < len(shaderName); i++ {
		h ^= uint32(shaderName[i])
		h *= 16777619
	}
	m["gpuProgramID"] = yScal(strconv.FormatUint(uint64(h&0x7fffffff), 10))
	setLabFloat(m["culling"], st.Culling)
	setLabFloat(m["zTest"], st.ZTest)
	setLabFloat(m["zWrite"], st.ZWrite)
	setLabFloat(m["zClip"], st.ZClip)
	setLabFloat(m["alphaToMask"], st.AlphaToMask)
	setLabFloat(m["offsetFactor"], st.OffsetFactor)
	setLabFloat(m["offsetUnits"], st.OffsetUnits)
	setLabFloat(m["stencilRef"], st.StencilRef)
	setLabFloat(m["stencilReadMask"], st.StencilRead)
	setLabFloat(m["stencilWriteMask"], st.StencilWrite)
	if so := m["stencilOp"]; so != nil && so.Map != nil {
		setLabFloat(so.Map["comp"], st.StComp)
		setLabFloat(so.Map["pass"], st.StPass)
		setLabFloat(so.Map["fail"], st.StFail)
		setLabFloat(so.Map["zFail"], st.StZFail)
	}
	if sf := m["stencilOpFront"]; sf != nil && sf.Map != nil {
		setLabFloat(sf.Map["comp"], st.FrontComp)
		setLabFloat(sf.Map["pass"], st.FrontPass)
		setLabFloat(sf.Map["fail"], st.FrontFail)
		setLabFloat(sf.Map["zFail"], st.FrontZFail)
	}
	if sb := m["stencilOpBack"]; sb != nil && sb.Map != nil {
		setLabFloat(sb.Map["comp"], st.BackComp)
		setLabFloat(sb.Map["pass"], st.BackPass)
		setLabFloat(sb.Map["fail"], st.BackFail)
		setLabFloat(sb.Map["zFail"], st.BackZFail)
	}
	for i := 0; i < 8; i++ {
		k := fmt.Sprintf("rtBlend%d", i)
		b := m[k]
		if b == nil || b.Map == nil {
			continue
		}
		bl := st.Blend[i]
		setLabFloat(b.Map["srcBlend"], bl.Src)
		setLabFloat(b.Map["destBlend"], bl.Dst)
		setLabFloat(b.Map["srcBlendAlpha"], bl.SrcAlpha)
		setLabFloat(b.Map["destBlendAlpha"], bl.DstAlpha)
		setLabFloat(b.Map["blendOp"], bl.Op)
		setLabFloat(b.Map["blendOpAlpha"], bl.OpAlpha)
		setLabFloat(b.Map["colMask"], bl.ColMask)
	}
	if tg := m["m_Tags"]; tg != nil && tg.Map != nil {
		tg.Map["tags"] = buildTagsSeq(st.Tags)
	}
	return node
}

func buildTagsSeq(tags []labTag) *yVal {
	seq := make([]*yVal, 0, len(tags))
	for _, t := range tags {
		seq = append(seq, &yVal{Map: map[string]*yVal{
			"first":  yScal(t.K),
			"second": yScal(t.V),
		}})
	}
	return &yVal{Seq: seq}
}

func buildPropTree(p labProp) *yVal {
	// m_Attributes 在 2022.3 负载里为空
	dt := defaultPropDefTex(p)
	_ = dt
	return &yVal{Map: map[string]*yVal{
		"m_Name":           yScal(p.Name),
		"m_Description":    yScal(p.Desc),
		"m_Attributes":     yEmptySeq(),
		"m_Type":           yScal(strconv.Itoa(p.Type)),
		"m_Flags":          yScal(strconv.FormatUint(uint64(p.Flags), 10)),
		"m_DefValue[0]":    yScal(yFloatStr(p.Def[0])),
		"m_DefValue[1]":    yScal(yFloatStr(p.Def[1])),
		"m_DefValue[2]":    yScal(yFloatStr(p.Def[2])),
		"m_DefValue[3]":    yScal(yFloatStr(p.Def[3])),
		"m_DefTexture":     &yVal{Map: map[string]*yVal{"m_DefaultName": yScal(p.TexName), "m_TexDim": yScal(strconv.Itoa(p.TexDim))}},
	}}
}

func defaultPropDefTex(p labProp) int { return p.TexDim }

// clearCommonParams 把 m_CommonParameters 的所有 vector 字段清空
func clearCommonParams(node *yVal) *yVal {
	if node == nil || node.Map == nil {
		return node
	}
	out := &yVal{Map: map[string]*yVal{}}
	for k := range node.Map {
		out.Map[k] = yEmptySeq()
	}
	return out
}

func buildPlayerProgram(tmpl *yVal, variants []compiledVariant, kwCount int, isVertex bool, gpuType int) *yVal {
	node := cloneY(tmpl)
	if node == nil || node.Map == nil {
		return node
	}
	m := node.Map
	m["m_SubPrograms"] = yEmptySeq()
	m["m_CommonParameters"] = clearCommonParams(m["m_CommonParameters"])
	if isVertex {
		tier := make([]*yVal, 0, len(variants))
		var pids []*yVal
		for _, v := range variants {
			it := &yVal{Map: map[string]*yVal{
				"m_BlobIndex":            yScal(strconv.Itoa(v.ProgID)),
				"m_KeywordIndices":       &yVal{Seq: func() []*yVal { out := make([]*yVal, len(v.Kws)); for i, k := range v.Kws { out[i] = yScal(strconv.Itoa(k)) }; return out }()},
				"m_ShaderRequirements":   yScal("33"),
				"m_GpuProgramType":       yScal(strconv.Itoa(gpuType)),
			}}
			tier = append(tier, it)
			pids = append(pids, yScal(strconv.Itoa(v.ParamID)))
		}
		outer := make([]*yVal, shaderHardwareTiers)
		pouter := make([]*yVal, shaderHardwareTiers)
		for i := 0; i < shaderHardwareTiers; i++ {
			outer[i] = yEmptySeq()
			pouter[i] = yEmptySeq()
		}
		outer[shaderHardwareTiers-1] = &yVal{Seq: tier}
		pouter[shaderHardwareTiers-1] = &yVal{Seq: pids}
		m["m_PlayerSubPrograms"] = &yVal{Seq: outer}
		m["m_ParameterBlobIndices"] = &yVal{Seq: pouter}
		mask := make([]*yVal, kwCount)
		for i := 0; i < kwCount; i++ {
			mask[i] = yScal(strconv.Itoa(i))
		}
		m["m_SerializedKeywordStateMask"] = &yVal{Seq: mask}
	} else {
		empty4 := func() *yVal {
			outer := make([]*yVal, shaderHardwareTiers)
			for i := range outer {
				outer[i] = yEmptySeq()
			}
			return &yVal{Seq: outer}
		}
		m["m_PlayerSubPrograms"] = empty4()
		m["m_ParameterBlobIndices"] = empty4()
		m["m_SerializedKeywordStateMask"] = yEmptySeq()
	}
	return node
}

// ---------------- 主构建入口 ----------------

type realShaderResult struct {
	Payload     []byte
	KeywordCnt  int
	VariantCnt  int
	PassCnt     int
	CompileTime time.Duration
}

func buildRealShaderPayload(sh *labShader, filePath, runtimeData string, logf func(string, ...interface{})) (*realShaderResult, error) {
	t0 := time.Now()
	if runtimeData == "" {
		return nil, fmt.Errorf("没有运行时 Data 目录")
	}
	projectDir := filepath.Dir(filePath)
	kwIdx := map[string]int{}
	for i, k := range sh.Keywords {
		kwIdx[k] = i
	}
	tmpl, err := ttDecodePayload(48, shaderStubPayload)
	if err != nil {
		return nil, err
	}
	pf := tmpl.get("m_ParsedForm")
	stateTmpl := pf.get("m_SubShaders").Seq[0].get("m_Passes").Seq[0].get("m_State")
	passTmpl := pf.get("m_SubShaders").Seq[0].get("m_Passes").Seq[0]
	subTmpl := pf.get("m_SubShaders").Seq[0]

	var entries [][]byte
	var subSeqs []*yVal
	totalVariants := 0

	for _, ss := range sh.SubShaders {
		if len(ss.Pass) == 0 {
			continue
		}
		var passSeqs []*yVal
		for pi, ps := range ss.Pass {
			if len(ps.Progs) == 0 {
				continue
			}
			prog := ps.Progs[0]
			progSrc := prog.Source
			if strings.Contains(progSrc, "#pragma surface") {
				if gen, ok := generateSurfaceSource(progSrc, sh); ok {
					progSrc = gen
				}
			}
			// 合并该 Pass 所有程序块的 pragma 关键字组
			var groups []labKwGroup
			seenG := map[string]bool{}
			for _, pr := range ps.Progs {
				for _, g := range pr.KW {
					key := fmt.Sprintf("%v|%v|%v", g.Local, g.Feature, strings.Join(g.Keywords, ","))
					if !seenG[key] {
						seenG[key] = true
						groups = append(groups, g)
					}
				}
			}
			variantKws := makePassVariants(groups, shaderMaxVariants)
			var compiled []compiledVariant
			nameOrder := []string{}
			nameSeen := map[string]bool{}
			addName := func(n string) {
				if n != "" && !nameSeen[n] {
					nameSeen[n] = true
					nameOrder = append(nameOrder, n)
				}
			}
			passName := ps.Name
			if passName == "" {
				passName = "Pass"
			}
			for _, kws := range variantKws {
				req := &shaderSnippetRequest{
					Source:         []byte(progSrc),
					AssetDirectory: "Assets",
					AssetName:      filepath.Base(filePath),
					ShaderName:     sh.Name,
					PassName:       passName,
					BuildTarget:    shaderBuildTargetUnix,
					Language:       int32(prog.Language),
					Platform:       shaderPlatformGLCore,
					ProgramMask:    6,
					StartLine:      1,
					Toolchain:      1,
					Enabled:        []string{"SHADER_API_DESKTOP", "SHADER_API_GLCORE"},
					Keywords:       kws,
				}
				sc, err := startShaderCompiler(runtimeData, projectDir, os.TempDir(), 20*time.Second)
				if err != nil {
					return nil, fmt.Errorf("启动 shader 编译器失败: %w", err)
				}
				rep, cerr := sc.Compile(req)
				sc.Close()
				if cerr != nil {
					if len(compiled) == 0 {
						return nil, fmt.Errorf("编译 %s pass#%d 失败: %w", sh.Name, pi, cerr)
					}
					if logf != nil {
						logf("着色器 %s：变体 %v 编译中断，已保留 %d 个变体", sh.Name, kws, len(compiled))
					}
					break
				}
				if !rep.Compiled || len(rep.Program) == 0 {
					if len(compiled) == 0 {
						return nil, fmt.Errorf("编译 %s pass#%d 未通过（%v）", sh.Name, pi, kws)
					}
					continue
				}
				ri := parseReflection(rep.Lines)
				for _, cb := range ri.CBs {
					addName(cb.Name)
					for _, c := range cb.Params {
						addName(c.Name)
					}
				}
				for _, b := range ri.CBinds {
					addName(b.Name)
				}
				for _, t := range ri.Texs {
					addName(t.Name)
				}
				progEntry := buildProgramEntry(kws, rep.Program, ri, int(rep.ProgramType))
				paramEntry := buildParamEntry(ri)
				pid := len(entries)
				entries = append(entries, progEntry)
				parid := len(entries)
				entries = append(entries, paramEntry)
				var idxs []int
				for _, k := range kws {
					if ix, ok := kwIdx[k]; ok {
						idxs = append(idxs, ix)
					}
				}
				sort.Ints(idxs)
				compiled = append(compiled, compiledVariant{Kws: idxs, ProgID: pid, ParamID: parid, ProgType: int(rep.ProgramType)})
			}
			if len(compiled) == 0 {
				return nil, fmt.Errorf("编译 %s pass#%d 没有得到可用程序", sh.Name, pi)
			}
			totalVariants += len(compiled)
			// 组装 Pass 树
			pn := cloneY(passTmpl)
			pm := pn.Map
			pm["m_Name"] = yScal(ps.Name)
			pm["m_UseName"] = yScal("")
			pm["m_Type"] = yScal("0")
			pm["m_TextureName"] = yScal("")
			pm["m_HasInstancingVariant"] = yScal("0")
			pm["m_HasProceduralInstancingVariant"] = yScal("0")
			pm["m_EditorDataHash"] = yEmptySeq()
			pm["m_Platforms"] = &yVal{Seq: []*yVal{yScal(strconv.Itoa(shaderPlatformGLCore))}}
			pm["m_ProgramMask"] = yScal("6")
			pm["m_Tags"] = &yVal{Map: map[string]*yVal{"tags": yEmptySeq()}}
			// m_NameIndices
			niSeq := make([]*yVal, 0, len(nameOrder))
			for i, n := range nameOrder {
				niSeq = append(niSeq, &yVal{Map: map[string]*yVal{"first": yScal(n), "second": yScal(strconv.Itoa(i))}})
			}
			pm["m_NameIndices"] = &yVal{Seq: niSeq}
			pm["m_State"] = buildStateTree(stateTmpl, ps.State, sh.Name+"/"+passName)
			pm["progVertex"] = buildPlayerProgram(passTmpl.get("progVertex"), compiled, len(sh.Keywords), true, shaderGpuTypeGLCore32)
			pm["progFragment"] = buildPlayerProgram(passTmpl.get("progFragment"), nil, len(sh.Keywords), false, 17)
			for _, k := range []string{"progGeometry", "progHull", "progDomain", "progRayTracing"} {
				pm[k] = buildPlayerProgram(passTmpl.get(k), nil, 0, false, 0)
			}
			passSeqs = append(passSeqs, pn)
		}
		if len(passSeqs) == 0 {
			continue
		}
		sn := cloneY(subTmpl)
		sn.Map["m_LOD"] = yScal(strconv.Itoa(ss.LOD))
		sn.Map["m_Tags"] = &yVal{Map: map[string]*yVal{"tags": buildTagsSeq(ss.Tags)}}
		sn.Map["m_Passes"] = &yVal{Seq: passSeqs}
		subSeqs = append(subSeqs, sn)
	}
	if len(subSeqs) == 0 {
		return nil, fmt.Errorf("Shader %s 没有可编译的 SubShader/Pass", sh.Name)
	}

	// 组装 blob
	nEntries := len(entries)
	headerLen := 4 + 12*nEntries
	offsets := make([]int, nEntries)
	cur := headerLen
	var raw []byte
	writeI32(&raw, nEntries)
	raw = append(raw, make([]byte, 12*nEntries)...)
	for i, e := range entries {
		offsets[i] = cur
		raw = append(raw, e...)
		for len(raw)%4 != 0 {
			raw = append(raw, 0)
		}
		cur = len(raw)
	}
	for i := 0; i < nEntries; i++ {
		off := 4 + 12*i
		binary.LittleEndian.PutUint32(raw[off:], uint32(offsets[i]))
		binary.LittleEndian.PutUint32(raw[off+4:], uint32(len(entries[i])))
		binary.LittleEndian.PutUint32(raw[off+8:], 0) // segment 0
	}
	comp := lz4CompressBlock(raw)

	// 改写 Shader(48) 顶层树
	tmpl.Map["m_Name"] = yScal(sh.Name)
	pf.Map["m_Name"] = yScal(sh.Name)
	pf.Map["m_KeywordNames"] = &yVal{Seq: func() []*yVal { out := make([]*yVal, len(sh.Keywords)); for i, k := range sh.Keywords { out[i] = yScal(k) }; return out }()}
	pf.Map["m_KeywordFlags"] = &yVal{Seq: func() []*yVal { out := make([]*yVal, len(sh.Keywords)); for i := range out { out[i] = yScal("0") }; return out }()}
	pf.Map["m_SubShaders"] = &yVal{Seq: subSeqs}
	pf.Map["m_CustomEditorName"] = yScal(sh.CustomEditor)
	pf.Map["m_FallbackName"] = yScal(sh.Fallback)
	pf.Map["m_Dependencies"] = yEmptySeq()
	pf.Map["m_CustomEditorForRenderPipelines"] = yEmptySeq()
	pf.Map["m_DisableNoSubshadersMessage"] = yScal("0")
	props := make([]*yVal, 0, len(sh.Props))
	for _, p := range sh.Props {
		props = append(props, buildPropTree(p))
	}
	pf.Map["m_PropInfo"] = &yVal{Map: map[string]*yVal{"m_Props": &yVal{Seq: props}}}
	tmpl.Map["platforms"] = &yVal{Seq: []*yVal{yScal(strconv.Itoa(shaderPlatformGLCore))}}
	tmpl.Map["offsets"] = &yVal{Seq: []*yVal{{Seq: []*yVal{yScal("0")}}}}
	tmpl.Map["compressedLengths"] = &yVal{Seq: []*yVal{{Seq: []*yVal{yScal(strconv.Itoa(len(comp)))}}}}
	tmpl.Map["decompressedLengths"] = &yVal{Seq: []*yVal{{Seq: []*yVal{yScal(strconv.Itoa(len(raw)))}}}}
	tmpl.Map["compressedBlob"] = yBytesSeq(comp)
	tmpl.Map["stageCounts"] = &yVal{Seq: []*yVal{yScal("2")}}
	tmpl.Map["m_Dependencies"] = yEmptySeq()
	tmpl.Map["m_NonModifiableTextures"] = yEmptySeq()
	tmpl.Map["m_ShaderIsBaked"] = yScal("1")

	if err := validateShaderTree(tmpl); err != nil {
		return nil, fmt.Errorf("Shader(48) 自校验失败: %w", err)
	}
	payload, err := encodeBuiltin(48, tmpl)
	if err != nil {
		return nil, fmt.Errorf("编码 Shader(48) 失败: %w", err)
	}
	return &realShaderResult{Payload: payload, KeywordCnt: len(sh.Keywords), VariantCnt: totalVariants, PassCnt: len(subSeqs[0].get("m_Passes").Seq), CompileTime: time.Since(t0)}, nil
}

// ---------------- 曲面着色器（#pragma surface）最小代码生成 ----------------

var (
	reSurfacePragma = regexp.MustCompile(`#pragma\s+surface\s+([A-Za-z_]\w*)\s+([A-Za-z_]\w*)([^\r\n]*)`)
	reInputStruct   = regexp.MustCompile(`(?s)struct\s+Input\s*\{(.*?)\}\s*;`)
	reInputField    = regexp.MustCompile(`([A-Za-z_]\w*(?:\s*<[^>]+>)?)\s+([A-Za-z_]\w*)\s*;`)
)

func generateSurfaceSource(src string, sh *labShader) (string, bool) {
	m := reSurfacePragma.FindStringSubmatch(src)
	if m == nil {
		return src, false
	}
	surfFunc := m[1]
	body := reSurfacePragma.ReplaceAllString(src, "")
	im := reInputStruct.FindStringSubmatch(body)
	if im == nil {
		return src, false
	}
	type fld struct{ typ, name string }
	var fields []fld
	for _, fm := range reInputField.FindAllStringSubmatch(im[1], -1) {
		fields = append(fields, fld{strings.TrimSpace(fm[1]), fm[2]})
	}
	var sb strings.Builder
	sb.WriteString("struct Input {\n")
	for i, f := range fields {
		fmt.Fprintf(&sb, "\t%s %s : TEXCOORD%d;\n", f.typ, f.name, i)
	}
	sb.WriteString("};\n")
	newInput := sb.String()
	body = reInputStruct.ReplaceAllString(body, newInput)

	var decls strings.Builder
	for _, p := range sh.Props {
		if p.Type == 4 {
			stName := p.Name + "_ST"
			if !strings.Contains(body, stName) {
				fmt.Fprintf(&decls, "float4 %s;\n", stName)
			}
		}
	}
	var vert strings.Builder
	vert.WriteString("struct v2f_surface { float4 pos : SV_POSITION; Input data; };\n")
	vert.WriteString("v2f_surface vert(appdata_full v) {\n\tv2f_surface o;\n\to.pos = UnityObjectToClipPos(v.vertex);\n\to.data = (Input)0;\n")
	for _, f := range fields {
		switch {
		case strings.HasPrefix(f.name, "uv2_"):
			tex := strings.TrimPrefix(f.name, "uv2_")
			if !strings.HasPrefix(tex, "_") { tex = "_" + tex }
			fmt.Fprintf(&vert, "\to.data.%s = TRANSFORM_TEX(v.texcoord1, %s);\n", f.name, tex)
		case strings.HasPrefix(f.name, "uv_"):
			tex := strings.TrimPrefix(f.name, "uv_")
			if !strings.HasPrefix(tex, "_") { tex = "_" + tex }
			fmt.Fprintf(&vert, "\to.data.%s = TRANSFORM_TEX(v.texcoord, %s);\n", f.name, tex)
		case f.name == "color":
			vert.WriteString("\to.data.color = v.color;\n")
		case f.name == "worldPos":
			vert.WriteString("\to.data.worldPos = mul(unity_ObjectToWorld, v.vertex).xyz;\n")
		case f.name == "worldNormal":
			vert.WriteString("\to.data.worldNormal = UnityObjectToWorldNormal(v.normal);\n")
		case f.name == "viewDir":
			vert.WriteString("\to.data.viewDir = normalize(WorldSpaceViewDir(v.vertex));\n")
		}
	}
	vert.WriteString("\treturn o;\n}\n")
	vert.WriteString("fixed4 frag(v2f_surface i) : SV_Target {\n\tInput IN = i.data;\n\tSurfaceOutput o;\n\to.Albedo = fixed3(0,0,0);\n\to.Normal = fixed3(0,0,1);\n\to.Emission = fixed3(0,0,0);\n\to.Specular = 0;\n\to.Alpha = 1;\n")
	fmt.Fprintf(&vert, "\t%s(IN, o);\n", surfFunc)
	vert.WriteString("\tfixed3 lightDir = normalize(_WorldSpaceLightPos0.xyz);\n\tfixed ndl = saturate(dot(normalize(o.Normal), lightDir));\n\tfixed3 lit = o.Emission + o.Albedo * (_LightColor0.rgb * ndl + UNITY_LIGHTMODEL_AMBIENT.rgb);\n\treturn fixed4(lit, o.Alpha);\n}\n")

	var out strings.Builder
	out.WriteString("#pragma vertex vert\n#pragma fragment frag\n#pragma target 3.0\n")
	out.WriteString("#include \"UnityCG.cginc\"\n#include \"UnityLightingCommon.cginc\"\n")
	out.WriteString("struct SurfaceOutput { fixed3 Albedo; fixed3 Normal; fixed3 Emission; half Specular; fixed Alpha; };\n")
	out.WriteString(decls.String())
	out.WriteString(body)
	out.WriteString("\n")
	out.WriteString(vert.String())
	return out.String(), true
}
