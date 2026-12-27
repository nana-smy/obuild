package main

// 原生场景写入器：把 .unity YAML 直接写成 Unity SerializedFile（版本 22，无 TypeTree，由运行时按内建类布局 + 程序集类布局读取），
// 不再依赖“运行时按 .obplan 重建”。同时写出配套的 sharedassets0.assets（承载 MonoBehaviour 引用的 MonoScript 对象）。
// 支持范围：GameObject(1)、Transform(4)、RectTransform(224)、MonoBehaviour(114，字段布局来自编译产物 Assembly-CSharp.dll)。
// 场景里出现其它组件类别 → 返回 unsupported，调用方回退到 0.3 的运行时重建模式。

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// ---------------------------------------------------------------- SerializedFile（v22）写入器

type sfType struct {
	ClassID     int32
	ScriptIndex int16
	ScriptID    [16]byte
	Hash        [16]byte
}

type sfObject struct {
	PathID  int64
	TypeIdx int32
	Data    []byte
}

type sfScriptRef struct {
	FileIdx int32 // 0=本文件, n=externals[n-1]
	PathID  int64
}

type sfFileWriter struct {
	UnityVersion string
	Platform     int32
	Types        []sfType
	Objects      []sfObject
	Scripts      []sfScriptRef
	Externals    []string
}

func (f *sfFileWriter) Bytes() []byte {
	// 对象表必须按 pathID 升序：引擎按 pathID 对对象表做二分查找，
	// 乱序时按 PPtr 找不到对象 → "GameObject contains a component type that is not recognized"/崩溃。
	objs := make([]sfObject, len(f.Objects))
	copy(objs, f.Objects)
	sort.Slice(objs, func(i, j int) bool { return objs[i].PathID < objs[j].PathID })
	var m bytes.Buffer
	w32 := func(v int32) { var b [4]byte; binary.LittleEndian.PutUint32(b[:], uint32(v)); m.Write(b[:]) }
	w16 := func(v int16) { var b [2]byte; binary.LittleEndian.PutUint16(b[:], uint16(v)); m.Write(b[:]) }
	w64 := func(v int64) { var b [8]byte; binary.LittleEndian.PutUint64(b[:], uint64(v)); m.Write(b[:]) }
	pad4 := func() { for m.Len()%4 != 0 { m.WriteByte(0) } }

	m.WriteString(f.UnityVersion)
	m.WriteByte(0)
	w32(f.Platform)
	m.WriteByte(0) // type tree disabled
	w32(int32(len(f.Types)))
	for _, t := range f.Types {
		w32(t.ClassID)
		m.WriteByte(0)
		w16(t.ScriptIndex)
		if t.ClassID == 114 {
			m.Write(t.ScriptID[:])
		}
		m.Write(t.Hash[:])
	}
	// 计算数据区布局（对象 8 字节对齐）
	rel := make([]int64, len(objs))
	cur := 0
	for i, o := range objs {
		cur = alignN(cur, 8)
		rel[i] = int64(cur)
		cur += len(o.Data)
	}
	dataLen := cur
	w32(int32(len(objs)))
	for i, o := range objs {
		pad4()
		w64(o.PathID)
		w64(rel[i])
		w32(int32(len(o.Data)))
		w32(o.TypeIdx)
	}
	w32(int32(len(f.Scripts)))
	for _, s := range f.Scripts {
		// LocalSerializedObjectIdentifier(v>=14)：i32 fileIndex + 4 字节对齐 + i64 pathID（每项 16 字节）
		w32(s.FileIdx)
		pad4()
		w64(s.PathID)
	}
	w32(int32(len(f.Externals)))
	for _, p := range f.Externals {
		m.WriteByte(0) // temp_empty = ""
		m.Write(make([]byte, 16))
		w32(0)
		m.WriteString(p)
		m.WriteByte(0)
	}
	w32(0) // ref types
	m.WriteByte(0)
	meta := m.Bytes()

	dataOffset := alignN(48+len(meta), 16)
	total := dataOffset + dataLen
	out := make([]byte, 0, total)
	hdr := make([]byte, 48)
	binary.BigEndian.PutUint32(hdr[8:], 22)
	binary.BigEndian.PutUint32(hdr[20:], uint32(len(meta)))
	binary.BigEndian.PutUint64(hdr[24:], uint64(total))
	binary.BigEndian.PutUint64(hdr[32:], uint64(dataOffset))
	out = append(out, hdr...)
	out = append(out, meta...)
	for len(out) < dataOffset {
		out = append(out, 0)
	}
	for i, o := range objs {
		for len(out) < dataOffset+int(rel[i]) {
			out = append(out, 0)
		}
		out = append(out, o.Data...)
	}
	for len(out) < total {
		out = append(out, 0)
	}
	return out
}

// ---------------------------------------------------------------- 内建类 oldTypeHash（Unity 2022.3 的类布局常量）

var sfClassHash = map[int32]string{
	1:   "86e34eb8ee7642b089fb98c9d81dd9b0",
	4:   "55ef5908c66860587f939791f59650e6",
	20:  "04247aea38f678e8f811634396cb4039",
	81:  "305e4aeacbb64b15862510dad47502cb",
	82:  "615d22f1dbb7206b1870a49854e33c55",
	104: "e6a22095c47fc0242ec186e321e8f960",
	157: "6a51273486ff0a7ab9f6df13917bc047",
	196: "306f0c2739dc8ad54fb4a1a44d1a3880",
	222: "5750e5904e20e1e9b768424d8704a10d",
	223: "8556c43f6c890fa6434554a82051e2de",
	224: "f0c041fa6395f9960c8b4d1ab9418f87",
	115: "1ef11aca485740f58970222ce928d7e9", // MonoScript
}

func hex16(s string) [16]byte {
	var o [16]byte
	b, _ := hexDecode16(s)
	copy(o[:], b)
	return o
}

func hexDecode16(s string) ([]byte, error) {
	if len(s) != 32 {
		return nil, fmt.Errorf("bad hex16")
	}
	out := make([]byte, 16)
	for i := 0; i < 16; i++ {
		v, err := strconv.ParseUint(s[i*2:i*2+2], 16, 8)
		if err != nil {
			return nil, err
		}
		out[i] = byte(v)
	}
	return out, nil
}

// ---------------------------------------------------------------- 二进制小工具

type binBuf struct {
	bytes.Buffer
	abase int // 对齐基准：嵌套 [Serializable] 类按自身起点对齐（原始数据实证：double 的 8 对齐相对类起点）
}

func (b *binBuf) i32(v int32)  { _ = binary.Write(&b.Buffer, binary.LittleEndian, v) }
func (b *binBuf) u32(v uint32) { _ = binary.Write(&b.Buffer, binary.LittleEndian, v) }
func (b *binBuf) i16(v int16)  { _ = binary.Write(&b.Buffer, binary.LittleEndian, v) }
func (b *binBuf) u16(v uint16) { _ = binary.Write(&b.Buffer, binary.LittleEndian, v) }
func (b *binBuf) i64(v int64)  { _ = binary.Write(&b.Buffer, binary.LittleEndian, v) }
func (b *binBuf) u64(v uint64) { _ = binary.Write(&b.Buffer, binary.LittleEndian, v) }
func (b *binBuf) u8(v byte)    { b.WriteByte(v) }
func (b *binBuf) f32(v float32) { _ = binary.Write(&b.Buffer, binary.LittleEndian, v) }
func (b *binBuf) pad4()        { for b.Len()%4 != 0 { b.WriteByte(0) } }
func (b *binBuf) str(s string) {
	b.u32(uint32(len(s)))
	b.WriteString(s)
	b.pad4()
}
func (b *binBuf) pptr(fileID int32, pathID int64) {
	b.i32(fileID)
	b.i64(pathID)
}

// ---------------------------------------------------------------- YAML 值解析

func yamlRefID(raw string) int64 {
	return parseFileIDRef(raw)
}

func yamlNum(raw, key string, def float64) float64 {
	if raw == "" {
		return def
	}
	i := strings.Index(raw, key+":")
	if i < 0 {
		return def
	}
	rest := strings.TrimSpace(raw[i+len(key)+1:])
	if j := strings.IndexAny(rest, ",}"); j >= 0 {
		rest = rest[:j]
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(rest), 64)
	if err != nil {
		return def
	}
	return v
}

func yamlScalarFloat(raw string, def float64) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return def
	}
	return v
}

func yamlInt(raw string, def int64) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		if u, uerr := strconv.ParseUint(raw, 10, 64); uerr == nil {
			return int64(u)
		}
		return def
	}
	return v
}

func yamlBool(raw string) bool {
	raw = strings.TrimSpace(raw)
	return raw == "1" || raw == "true" || raw == "True"
}

// blockItems：把 `- xxx` 块拆成项列表（没有块时返回 nil,false）
func blockItems(d *yDoc, key string) ([]string, bool) {
	items, ok := d.blocks[key]
	if !ok || len(items) == 0 {
		return nil, false
	}
	if len(items) == 1 && strings.TrimSpace(items[0]) == "[]" {
		return nil, true
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		if strings.HasPrefix(it, "- ") {
			out = append(out, strings.TrimSpace(it[2:]))
		} else {
			out = append(out, strings.TrimSpace(it))
		}
	}
	return out, true
}

// ---------------------------------------------------------------- 场景 → 原生 SerializedFile

var tagIDs = map[string]uint16{
	"Untagged": 0, "Respawn": 1, "Finish": 2, "EditorOnly": 3, "MainCamera": 4, "Player": 5, "GameController": 6,
}

type nativeSceneResult struct {
	Supported      bool   `json:"supported"`
	Reason         string `json:"reason,omitempty"`
	Scene          string `json:"scene"`
	Objects        int    `json:"objects"`
	GameObjects    int    `json:"game_objects"`
	Transforms     int    `json:"transforms"`
	MonoBehaviours int    `json:"mono_behaviours"`
	Scripts        int    `json:"scripts"`
	MonoScript     []string `json:"-"`
}

type nativeBuilder struct {
	layouts   *layoutMap
	guidMap   map[string]string // m_Script.guid → 类名
	dllRes    *dllScriptResolution
	version   string
	platform  int32
	scriptID  map[string]int64 // 类名 → sharedassets0.assets 里的 MonoScript pathID
	scriptOrd []string
	baker     *assetBaker
	classGuid map[string]string
}

func newNativeBuilder(layouts *layoutMap, guidMap map[string]string, unityVersion string) *nativeBuilder {
	return &nativeBuilder{layouts: layouts, guidMap: guidMap, version: unityVersion, platform: 19, scriptID: map[string]int64{}}
}

// resolveClass：类名（短名或全名）→ 布局表里的全名与布局；短名按命名空间后缀匹配，优先 Assembly-CSharp
func (nb *nativeBuilder) resolveClass(cn string) (string, *typeLayout) {
	okCls := func(t *typeLayout) bool { return t != nil && t.Kind == "class" && (t.MB || t.SO) }
	if tl := nb.layouts.Types[cn]; okCls(tl) {
		return cn, tl
	}
	best := ""
	for k, v := range nb.layouts.Types {
		if !strings.HasSuffix(k, "."+cn) || !okCls(v) {
			continue
		}
		if best == "" || (v.Asm == "Assembly-CSharp" && nb.layouts.Types[best].Asm != "Assembly-CSharp") || (v.Asm == nb.layouts.Types[best].Asm && k < best) {
			best = k
		}
	}
	if best != "" {
		return best, nb.layouts.Types[best]
	}
	return cn, nil
}

func (nb *nativeBuilder) monoScriptPayload(className string) []byte {
	var b binBuf
	ns := ""
	full := className
	if i := strings.LastIndex(className, "."); i >= 0 {
		ns = className[:i]
		full = className[i+1:]
	}
	b.str(className) // m_Name
	b.i32(0)         // m_ExecutionOrder
	b.Write(make([]byte, 16))
	b.str(full) // m_ClassName
	b.str(ns)   // m_Namespace
	asm := "Assembly-CSharp"
	if nb.dllRes != nil {
		if a, ok := nb.dllRes.AsmByClass[className]; ok && a != "" {
			asm = a
		}
	}
	b.str(asm) // m_AssemblyName
	return b.Bytes()
}

// buildSF：把一个场景的 yDoc 转成 SerializedFile。不支持的内容 → Supported=false。
func (nb *nativeBuilder) buildSF(sceneName string, docs []*yDoc) (*sfFileWriter, *nativeSceneResult, error) {
	// 安装场景侧 PPtr 解析钩子（带 guid 的外部引用 → 资产包共享资产）
	oldRef, oldLocal := gRefHook, gLocalHook
	if nb.baker != nil {
		gRefHook = nb.baker.resolveSceneRef
	}
	gLocalHook = nil
	defer func() { gRefHook, gLocalHook = oldRef, oldLocal }()
	res := &nativeSceneResult{Scene: sceneName}
	f := &sfFileWriter{UnityVersion: nb.version, Platform: nb.platform}
	typeIdx := map[int32]int32{}

	// 场景里出现的内建类别必须都在支持集合内
	supported := map[int]bool{1: true, 4: true, 224: true, 114: true}
	for _, d := range docs {
		if !sceneWhitelist[d.ClassID] && !builtinClassSupported(int32(d.ClassID)) {
			continue
		}
		if !supported[d.ClassID] && !builtinClassSupported(int32(d.ClassID)) {
			res.Supported = false
			res.Reason = fmt.Sprintf("组件类别 %d(%s) 需要纹理/材质/渲染资产布局，未纳入原生写入器", d.ClassID, d.Kind)
			return nil, res, nil
		}
	}

	// 选对象：只取白名单且非 prefab 引用
	var picked []*yDoc
	for _, d := range docs {
		if !sceneWhitelist[d.ClassID] && !builtinClassSupported(int32(d.ClassID)) {
			continue
		}
		if parseFileIDRef(d.kv["m_PrefabInstance"]) != 0 || parseFileIDRef(d.kv["m_CorrespondingSourceObject"]) != 0 {
			continue
		}
		picked = append(picked, d)
	}

	// 第一遍：收集 MonoBehaviour 的类名 → 确定脚本表
	scriptIndex := map[string]int16{}
	mbTypeIdx := map[string]int32{}
	var mbDocs []*yDoc
	mbClass := map[int64]string{}
	for _, d := range picked {
		if d.ClassID != 114 {
			continue
		}
		cn := nb.mbClassName(d)
		if cn == "" {
			res.Supported = false
			res.Reason = "场景中的 MonoBehaviour 无法把 m_Script.guid 映射到类（DLL/包内脚本）"
			return nil, res, nil
		}
		tl := nb.layouts.Types[cn]
		if tl == nil {
			// 允许短名匹配（namespace 省略）：优先 Assembly-CSharp，其次按名字典序取第一个，保证确定性
			best := ""
			for k, v := range nb.layouts.Types {
				if !strings.HasSuffix(k, "."+cn) || !v.MB {
					continue
				}
				if best == "" || (v.Asm == "Assembly-CSharp" && nb.layouts.Types[best].Asm != "Assembly-CSharp") || (v.Asm == nb.layouts.Types[best].Asm && k < best) {
					best = k
				}
			}
			if best != "" {
				cn = best
				tl = nb.layouts.Types[best]
			}
		}
		if tl == nil || !tl.MB {
			res.Supported = false
			res.Reason = "找不到脚本类型 " + cn + " 的字段布局（不在编译产物里）"
			return nil, res, nil
		}
		if _, ok := scriptIndex[cn]; !ok {
			scriptIndex[cn] = int16(len(f.Scripts))
			f.Scripts = append(f.Scripts, sfScriptRef{FileIdx: levelFileID_Shared0, PathID: 0})
			if _, have := nb.scriptID[cn]; !have {
				pid := int64(1000 + len(nb.scriptOrd) + 1)
				nb.scriptID[cn] = pid
				nb.scriptOrd = append(nb.scriptOrd, cn)
			}
			f.Scripts[scriptIndex[cn]].PathID = nb.scriptID[cn]
			mbTypeIdx[cn] = int32(len(f.Types))
			t114 := sfType{ClassID: 114, ScriptIndex: scriptIndex[cn]}
			// 114 类型项的 16 字节 scriptID：与编辑器构建产物一致，写脚本 .cs.meta 的 GUID（32 位十六进制）
			if g := nb.mbScriptGuid(d); len(g) == 32 {
				if gb, err := hex.DecodeString(g); err == nil {
					copy(t114.ScriptID[:], gb)
				}
			}
			f.Types = append(f.Types, t114)
		}
		mbClass[d.FileID] = cn
		mbDocs = append(mbDocs, d)
	}
	f.Externals = assetExternalsLevel

	// 类型表：先建内建类型
	addType := func(cid int32) int32 {
		if idx, ok := typeIdx[cid]; ok {
			return idx
		}
		t := sfType{ClassID: cid, ScriptIndex: -1} // 非 114 类型必须写 -1，写 0 会被引擎当成脚本索引越界读取
		if h, ok := sfClassHash[cid]; ok {
			t.Hash = hex16(h)
		}
		idx := int32(len(f.Types))
		f.Types = append(f.Types, t)
		typeIdx[cid] = idx
		return idx
	}

	// 建立 GameObject / Transform 索引以还原父子与组件
	goDoc := map[int64]*yDoc{}
	for _, d := range picked {
		if d.ClassID == 1 {
			goDoc[d.FileID] = d
		}
	}

	var objs []sfObject
	addObj := func(pathID int64, typeID int32, data []byte) {
		objs = append(objs, sfObject{PathID: pathID, TypeIdx: typeID, Data: data})
	}

	for _, d := range picked {
		switch d.ClassID {
		case 1:
			// m_Component 列表：来自 block "m_Component" 的 "- component: {fileID: N}"
			var compIDs []int64
			if items, ok := blockItems(d, "m_Component"); ok {
				for _, it := range items {
					if id := yamlRefID(it); id != 0 {
						compIDs = append(compIDs, id)
					}
				}
			}
			var b binBuf
			b.u32(uint32(len(compIDs)))
			for _, id := range compIDs {
				b.pptr(0, id)
			}
			b.u32(uint32(yamlInt(d.kv["m_Layer"], 0)))
			b.str(d.kv["m_Name"])
			b.u16(tagIDs[strings.TrimSpace(d.kv["m_TagString"])])
			if yamlBool(d.kv["m_IsActive"]) {
				b.u8(1)
			} else {
				b.u8(0)
			}
			addObj(d.FileID, addType(1), b.Bytes())
			res.Objects++
			res.GameObjects++

		case 4, 224:
			var b binBuf
			b.pptr(0, yamlRefID(d.kv["m_GameObject"]))
			rot := d.kv["m_LocalRotation"]
			b.f32(float32(yamlNum(rot, "x", 0)))
			b.f32(float32(yamlNum(rot, "y", 0)))
			b.f32(float32(yamlNum(rot, "z", 0)))
			b.f32(float32(yamlNum(rot, "w", 1)))
			pos := d.kv["m_LocalPosition"]
			b.f32(float32(yamlNum(pos, "x", 0)))
			b.f32(float32(yamlNum(pos, "y", 0)))
			b.f32(float32(yamlNum(pos, "z", 0)))
			sc := d.kv["m_LocalScale"]
			sx, sy, sz := yamlNum(sc, "x", 1), yamlNum(sc, "y", 1), yamlNum(sc, "z", 1)
			if sx == 0 && sy == 0 && sz == 0 {
				sx, sy, sz = 1, 1, 1
			}
			b.f32(float32(sx))
			b.f32(float32(sy))
			b.f32(float32(sz))
			var kids []int64
			if items, ok := blockItems(d, "m_Children"); ok {
				for _, it := range items {
					if id := yamlRefID(it); id != 0 {
						kids = append(kids, id)
					}
				}
			}
			b.u32(uint32(len(kids)))
			for _, id := range kids {
				b.pptr(0, id)
			}
			b.pptr(0, yamlRefID(d.kv["m_Father"]))
			if d.ClassID == 224 {
				for _, k := range []string{"m_AnchorMin", "m_AnchorMax", "m_AnchoredPosition", "m_SizeDelta", "m_Pivot"} {
					raw := d.kv[k]
					def := 0.0
					if k == "m_Pivot" {
						def = 0.5
					}
					b.f32(float32(yamlNum(raw, "x", def)))
					b.f32(float32(yamlNum(raw, "y", def)))
				}
			}
			addObj(d.FileID, addType(int32(d.ClassID)), b.Bytes())
			res.Objects++
			res.Transforms++

		case 114:
			cn := mbClass[d.FileID]
			tl := nb.layouts.Types[cn]
			var b binBuf
			b.pptr(0, yamlRefID(d.kv["m_GameObject"]))
			if yamlBool(d.kv["m_Enabled"]) {
				b.u8(1)
			} else {
				b.u8(0)
			}
			b.pad4()
			// 玩家构建产物中 MonoBehaviour 负载在 m_Enabled 之后自带 m_Script（PPtr：fileIndex + pathID）
			// 和 m_Name（string）：引擎从负载里抽出脚本引用（ExtractScriptTypeReference）来配对托管类。
			b.pptr(levelFileID_Shared0, nb.scriptID[cn])
			b.str("")
			tree := yDocTree(d)
			if tree == nil || tree.Map == nil {
				tree = &yVal{Map: map[string]*yVal{}}
			}
			mbTraceCur = cn
			if err := nb.writeManagedFields(&b, tl, tree, 0); err != nil {
				res.Supported = false
				res.Reason = fmt.Sprintf("脚本 %s：%v", cn, err)
				return nil, res, nil
			}
			addObj(d.FileID, mbTypeIdx[cn], b.Bytes())
			res.Objects++
			res.MonoBehaviours++
		default:
			// 玩家构建的场景 SerializedFile 不含 OcclusionCullingSettings(class 29)：原始 2021.3 与 2022.3 模板的 level0 都没有它
			if d.ClassID == 29 {
				continue
			}
			if builtinClassSupported(int32(d.ClassID)) {
				data, err := encodeBuiltin(int32(d.ClassID), yDocTree(d))
				if err != nil {
					res.Supported = false
					res.Reason = fmt.Sprintf("内建类 %d(%s) 序列化失败：%v", d.ClassID, d.Kind, err)
					return nil, res, nil
				}
				addObj(d.FileID, addType(int32(d.ClassID)), data)
				res.Objects++
			}
		}
	}
	f.Objects = objs
	res.Supported = true
	res.Scripts = len(f.Scripts)
	res.MonoScript = nb.scriptOrd
	return f, res, nil
}

// scriptGuidForClass：类名 → .cs.meta 的 guid（反向查 guidMap）
func (nb *nativeBuilder) scriptGuidForClass(cn string) string {
	if g, ok := nb.classGuid[cn]; ok {
		return g
	}
	g := ""
	for gg, cc := range nb.guidMap {
		if cc == cn && len(gg) == 32 && (g == "" || gg < g) {
			g = gg
		}
	}
	if nb.classGuid == nil {
		nb.classGuid = map[string]string{}
	}
	nb.classGuid[cn] = g
	return g
}

func (nb *nativeBuilder) mbScriptGuid(d *yDoc) string {
	script := d.kv["m_Script"]
	i := strings.Index(script, "guid:")
	if i < 0 {
		return ""
	}
	rest := script[i+5:]
	if j := strings.IndexAny(rest, ",}"); j >= 0 {
		rest = rest[:j]
	}
	return strings.TrimSpace(rest)
}

// mbClassName：从 doc 的 m_Script.guid 经 guid→类名 映射反查；DLL 脚本用 (guid,fileID) 指纹表
func (nb *nativeBuilder) mbClassName(d *yDoc) string {
	script := d.kv["m_Script"]
	i := strings.Index(script, "guid:")
	if i < 0 {
		return ""
	}
	rest := script[i+5:]
	if j := strings.IndexAny(rest, ",}"); j >= 0 {
		rest = rest[:j]
	}
	g := strings.TrimSpace(rest)
	if c, ok := nb.guidMap[g]; ok {
		return c
	}
	if nb.dllRes != nil {
		fid, _ := parseStoreRef(script)
		if c, ok := nb.dllRes.ClassByKey[dllScriptKey{Guid: g, FileID: fid}]; ok {
			return c
		}
	}
	return ""
}

// dllScriptPathID：插件 DLL 的（guid, DLL 内脚本 fileID）→ sharedassets0.assets 的 MonoScript pathID
func (nb *nativeBuilder) dllScriptPathID(guid string, fileID int64) (int64, bool) {
	if nb.dllRes == nil {
		return 0, false
	}
	cn, ok := nb.dllRes.ClassByKey[dllScriptKey{Guid: guid, FileID: fileID}]
	if !ok || cn == "" {
		return 0, false
	}
	if id, have := nb.scriptID[cn]; have {
		return id, true
	}
	id := int64(1000 + len(nb.scriptOrd) + 1)
	nb.scriptID[cn] = id
	nb.scriptOrd = append(nb.scriptOrd, cn)
	return id, true
}

// buildSharedAssets：把所有 MonoScript 写进 sharedassets0.assets（SerializedFile，type 115）
func (nb *nativeBuilder) buildSharedAssets() []byte {
	f := &sfFileWriter{UnityVersion: nb.version, Platform: nb.platform, Externals: assetExternalsShared0}
	f.Types = []sfType{{ClassID: 115, ScriptIndex: -1, Hash: hex16(sfClassHash[115])}}
	for _, cn := range nb.scriptOrd {
		f.Objects = append(f.Objects, sfObject{PathID: nb.scriptID[cn], TypeIdx: 0, Data: nb.monoScriptPayload(cn)})
	}
	return f.Bytes()
}

// ErrUnsupportedNative 表示场景含有原生写入器尚未支持的组件
var ErrUnsupportedNative = errors.New("native scene writer: unsupported content")

// nativeScenesResult 汇总原生写入结果
type nativeScenesResult struct {
	Scenes     []*nativeSceneResult
	Done       bool
	AssetStats string
}

// tryNativeScenes：尝试把全部场景写成原生 SerializedFile；任何一个场景不支持 → Done=false（调用方回退）
func tryNativeScenes(project, dataDir, compiledDir string, r *runtimeInfo, scenes []string, guidMap map[string]string) (*nativeScenesResult, error) {
	workDir := filepath.Join(filepath.Dir(dataDir), "obuild-native")
	// 插件 DLL 脚本（m_Script 指向 *.dll）：先扫引用，再把对应 DLL 一起交给 layout dumper，指纹反查类名
	dllIdx, derr := collectDLLScriptRefs(project)
	if derr != nil {
		return nil, derr
	}
	managedDir := filepath.Join(dataDir, "Managed")
	var extraDLL []string
	seenDLL := map[string]bool{}
	for key, sets := range dllIdx.Docs {
		hasFields := false
		for _, s := range sets {
			if len(s) > 0 {
				hasFields = true
				break
			}
		}
		if !hasFields {
			continue
		}
		dn := dllIdx.GuidToDLL[key.Guid]
		if seenDLL[dn] {
			continue
		}
		seenDLL[dn] = true
		p := filepath.Join(managedDir, dn+".dll")
		if _, serr := os.Stat(p); serr != nil {
			fmt.Printf("  [原生场景] 插件 DLL 缺失: %s（m_Script 引用 %s）\n", p, key.Guid)
			continue
		}
		extraDLL = append(extraDLL, p)
	}
	layouts, err := loadAssemblyLayouts(r, compiledDir, workDir, extraDLL...)
	if err != nil {
		return nil, err
	}
	dllRes := resolveDLLScripts(layouts, dllIdx)
	saveDLLScriptMap(filepath.Join(workDir, "dll_scripts.json"), dllRes, dllIdx)
	if len(dllIdx.Docs) > 0 {
		fmt.Printf("  [DLL 脚本] 引用 %d 个 (guid,fileID)：指纹解析 %d 个，未解析 %d，歧义 %d（DLL %d 个: %s）\n",
			len(dllIdx.Docs), len(dllRes.ClassByKey), len(dllRes.Unresolved), len(dllRes.Ambiguous), len(extraDLL), strings.Join(sortedKeys(seenDLL), ","))
		for _, a := range dllRes.Ambiguous {
			fmt.Printf("    [DLL 脚本] 歧义: %s\n", a)
		}
		for _, u := range dllRes.Unresolved {
			fmt.Printf("    [DLL 脚本] 未解析: %s\n", u)
		}
	}
	ver := r.VerFull
	if ver == "" {
		ver = r.VerString
	}
	nb := newNativeBuilder(layouts, guidMap, ver)
	nb.dllRes = dllRes
	nb.baker = newAssetBaker(project, nb)
	out := &nativeScenesResult{}
	var files [][]byte
	for _, rel := range scenes {
		p := filepath.Join(project, filepath.FromSlash(rel))
		if _, err := os.Stat(p); err != nil {
			continue
		}
		docs, err := parseUnityYAML(p)
		if err != nil {
			return nil, err
		}
		name := strings.TrimSuffix(filepath.Base(rel), ".unity")
		f, res, err := nb.buildSF(name, docs)
		if err != nil {
			return nil, err
		}
		out.Scenes = append(out.Scenes, res)
		if !res.Supported {
			out.Done = false
			return out, nil
		}
		files = append(files, f.Bytes())
	}
	// 全部场景都支持 → 落盘
	for i, b := range files {
		if err := os.WriteFile(filepath.Join(dataDir, fmt.Sprintf("level%d", i)), b, 0o644); err != nil {
			return nil, err
		}
	}
	// Resources：烘 Assets/Resources → resources.assets + ResourceManager 容器（先于 sharedassets0 写入，脚本可能新增）
	if resInfo, rerr := tryNativeResources(project, dataDir, nb); rerr != nil {
		fmt.Printf("  [Resources] 失败: %v\n", rerr)
	} else if resInfo != nil && len(resInfo.Entries) > 0 {
		fmt.Printf("  [Resources] %d 条资源（对象 %d，.resS %.1f MB，告警 %d）→ resources.assets + ResourceManager.m_Container\n",
			len(resInfo.Entries), resInfo.Objects, float64(resInfo.ResSBytes)/1e6, resInfo.Warns)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "sharedassets0.assets"), nb.buildSharedAssets(), 0o644); err != nil {
		return nil, err
	}
	if err := nb.baker.writeTo(dataDir); err != nil {
		return nil, err
	}
	// 清掉模板遗留的流式数据/资源文件（它们属于模板 sharedassets0/1，留着会被引擎误读）
	for _, junk := range []string{"sharedassets0.assets.resS", "sharedassets0.resource", "sharedassets1.resource"} {
		_ = os.Remove(filepath.Join(dataDir, junk))
	}
	bk := nb.baker
	out.AssetStats = fmt.Sprintf("资产源 %d 个、对象 %d 个；MonoScript %d；引用失败 %d；告警 %d", len(bk.src), bk.nObjects, len(nb.scriptOrd), len(bk.statFail), bk.warnN)
	out.Done = true
	return out, nil
}
// sceneRelPaths：把构建场景列表规范成 Assets/... 相对路径（跳过不存在的）
func sceneRelPaths(project string, scenes []string) []string {
	out := make([]string, 0, len(scenes))
	for _, rel := range scenes {
		rel = filepath.ToSlash(rel)
		if _, err := os.Stat(filepath.Join(project, filepath.FromSlash(rel))); err != nil {
			continue
		}
		out = append(out, rel)
	}
	return out
}

func alignN(n, a int) int {
	if a <= 1 {
		return n
	}
	if r := n % a; r != 0 {
		return n + a - r
	}
	return n
}

// isTMPTextClass：沿布局表的基类链判断某脚本类型是否继承自 TMPro.TMP_Text
func (nb *nativeBuilder) isTMPTextClass(cn string) bool {
	cur := cn
	for i := 0; i < 32 && cur != ""; i++ {
		if cur == "TMPro.TMP_Text" {
			return true
		}
		tl := nb.layouts.Types[cur]
		if tl == nil || tl.Base == "" {
			return false
		}
		if tl.Base == "UnityEngine.MonoBehaviour" || tl.Base == "System.Object" {
			return false
		}
		cur = tl.Base
	}
	return false
}
