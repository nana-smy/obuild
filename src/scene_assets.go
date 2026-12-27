package main

// 资产层烘焙：把场景/预制体里带 guid 的跨资产 PPtr（prefab、Sprite、Material、Texture2D、ScriptableObject、
// TMP 字体/设置、音频片段等）从工程源码直接烘焙成 obuild 自己写出的 sharedassets1.assets（SerializedFile v22）。
//
// 设计：
//   * 输出文件一律是 sharedassets1.assets（外部资源表见 assetExternalsLevel / assetExternalsAssets）
//   * 每个源资产文件（.prefab/.asset/.mat/.anim/.png/...）被首次引用时整体烘焙：
//     源 pathID（prefab 内部 fileID 等）→ 新的全局 pathID，写入映射表 st.ids
//   * 烘焙过程中再遇到带 guid 的引用 → 递归 ensureBaked；本地引用 → st.ids 重映射
//   * 通过包级钩子 gRefHook / gLocalHook 把 PPtr 解析注入到 typetree 写入器与托管字段写入器

import (
	"bytes"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

const (
	guidBuiltinExtra = "0000000000000000f000000000000000"
	guidDefaultRes   = "0000000000000000e000000000000000"
)

// 外部资源表（每个文件的 externals 下标 0 → fileID 1）
var (
	assetExternalsLevel = []string{
		"globalgamemanagers.assets",       // fileID 1
		"sharedassets0.assets",            // fileID 2（MonoScript）
		"sharedassets1.assets",            // fileID 3（本烘焙器写出的资产包）
		"Library/unity default resources", // fileID 4
		"Resources/unity_builtin_extra",   // fileID 5
	}
	assetExternalsAssets = []string{
		"globalgamemanagers.assets",       // fileID 1
		"sharedassets0.assets",            // fileID 2
		"Library/unity default resources", // fileID 3
		"Resources/unity_builtin_extra",   // fileID 4
	}
	assetExternalsShared0 = []string{
		"Library/unity default resources",
		"Resources/unity_builtin_extra",
	}
)

const (
	levelFileID_Shared0 = 2
	levelFileID_Shared1 = 3
	levelFileID_Default = 4
	levelFileID_Extra   = 5

	assetsFileID_Shared0 = 2
	assetsFileID_Default = 3
	assetsFileID_Extra   = 4
)

// 供 writeTT / writeManagedValue 使用的 PPtr 解析钩子（单线程构建，进入/退出时保存恢复）
var (
	gRefHook   func(guid string, fileID int64) (int32, int64)
	gLocalHook func(pathID int64) int64
)

type assetSrc struct {
	rel   string
	state int // 1=烘焙中 2=完成
	ids   map[int64]int64
	docs  []*yDoc
}

type assetBaker struct {
	project   string
	nb        *nativeBuilder
	guidToRel map[string]string
	f         *sfFileWriter
	typeIdx   map[string]int32
	scripts   map[string]int16 // 类名 → f.Scripts 下标
	src       map[string]*assetSrc
	nextID    int64
	resS       bytes.Buffer // → <streamName>
	streamName string       // 流式贴图指向的 .resS 文件名
	audioRes     bytes.Buffer // 音频字节流（.ogg 原样）→ <audioResName>.resource
	audioResName string       // 归属的 .assets 文件名（AudioClip.m_Resource.m_Source）
	nObjects  int
	warnN     int
	warned    map[string]bool
	statRef   map[string]int // 资产类型 → 被解析引用次数
	statFail  map[string]int
	runtimeData string // Unity 运行时 Data 目录（用于调 UnityShaderCompiler 真实编译着色器）
}

func buildAssetGuidIndex(project string) map[string]string {
	m := map[string]string{}
	for _, base := range []string{"Assets", "Packages"} {
		root := filepath.Join(project, base)
		if _, err := os.Stat(root); err != nil {
			continue
		}
		_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".meta") {
				return nil
			}
			raw, rerr := os.ReadFile(path)
			if rerr != nil {
				return nil
			}
			head := raw
			if len(head) > 4096 {
				head = head[:4096]
			}
			for _, ln := range strings.Split(string(head), "\n") {
				if strings.HasPrefix(ln, "guid: ") {
					g := strings.TrimSpace(ln[6:])
					if len(g) == 32 {
						rel, rerr := filepath.Rel(project, strings.TrimSuffix(path, ".meta"))
						if rerr == nil {
							m[g] = filepath.ToSlash(rel)
						}
					}
					break
				}
			}
			return nil
		})
	}
	return m
}

func newAssetBaker(project string, nb *nativeBuilder) *assetBaker {
	bk := &assetBaker{
		project:   project,
		nb:        nb,
		guidToRel: buildAssetGuidIndex(project),
		f: &sfFileWriter{
			UnityVersion: nb.version,
			Platform:     nb.platform,
			Externals:    assetExternalsAssets,
		},
		typeIdx:  map[string]int32{},
		scripts:  map[string]int16{},
		src:      map[string]*assetSrc{},
		nextID:   5000000,
		streamName: "sharedassets1.assets.resS",
		audioResName: "sharedassets1.assets",
		warned:     map[string]bool{},
		statRef:  map[string]int{},
		statFail: map[string]int{},
	}
	if r, err := findRuntime(); err == nil {
		bk.runtimeData = r.Data
	}
	return bk
}

func (bk *assetBaker) newID() int64 {
	id := bk.nextID
	bk.nextID++
	return id
}

func (bk *assetBaker) objlog(rel string, cid int32, cn string, id int64, size int) {
	if lg := os.Getenv("OBUILD_BAKE_LOG"); lg != "" {
		f, err := os.OpenFile(lg, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			fmt.Fprintf(f, "%s\t%d\t%s\t%d\t%d\n", rel, cid, cn, id, size)
			f.Close()
		}
	}
}

func (bk *assetBaker) warnf(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	bk.warnN++
	if len(bk.warned) < 40 && !bk.warned[msg] {
		bk.warned[msg] = true
		fmt.Printf("    [资产烘焙] %s\n", msg)
	}
}

// ---------------------------------------------------------------- 钩子：场景侧引用解析

// resolveSceneRef：场景文件（levelN）里带 guid 的 PPtr → (外部文件 fileID, 目标文件内 pathID)
func (bk *assetBaker) resolveSceneRef(guid string, fileID int64) (int32, int64) {
	bk.statRef[guid]++
	if guid == guidBuiltinExtra {
		return levelFileID_Extra, fileID
	}
	if guid == guidDefaultRes {
		return levelFileID_Default, fileID
	}
	rel, ok := bk.guidToRel[guid]
	if !ok {
		bk.warnf("场景引用未知 guid %s（fileID=%d）", guid, fileID)
		return 0, 0
	}
	if strings.HasSuffix(strings.ToLower(rel), ".dll") {
		// 插件 DLL 里的脚本（如 UnityEngine.UI.dll / Unity.TextMeshPro.dll）：DLL 子资产 fileID 是 MonoScript 指纹，
		// 直接映射到 sharedassets0.assets 里对应的 MonoScript 对象（动画曲线绑定等需要它）。
		if sid, ok := bk.nb.dllScriptPathID(guid, fileID); ok {
			return levelFileID_Shared0, sid
		}
	}
	st := bk.ensureBaked(rel)
	if st == nil {
		return 0, 0
	}
	nid, ok := st.ids[fileID]
	if !ok {
		if alt, ok2 := bk.guessSubAsset(st); ok2 {
			nid, ok = alt, true
		}
	}
	if !ok {
		bk.warnf("%s：找不到源 pathID %d（场景引用）", rel, fileID)
		bk.statFail[rel]++
		return 0, 0
	}
	return levelFileID_Shared1, nid
}

// ---------------------------------------------------------------- 钩子：资产包内部引用解析

func (bk *assetBaker) bakeExternal(guid string, fileID int64) (int32, int64) {
	if guid == guidBuiltinExtra {
		return assetsFileID_Extra, fileID
	}
	if guid == guidDefaultRes {
		return assetsFileID_Default, fileID
	}
	rel, ok := bk.guidToRel[guid]
	if !ok {
		bk.warnf("资产引用未知 guid %s（fileID=%d）", guid, fileID)
		return 0, 0
	}
	if strings.HasSuffix(strings.ToLower(rel), ".dll") {
		if sid, ok := bk.nb.dllScriptPathID(guid, fileID); ok {
			return assetsFileID_Shared0, sid
		}
	}
	st := bk.ensureBaked(rel)
	if st == nil {
		return 0, 0
	}
	nid, ok := st.ids[fileID]
	if !ok {
		if alt, ok2 := bk.guessSubAsset(st); ok2 {
			nid, ok = alt, true
		}
	}
	if !ok {
		bk.warnf("%s：找不到源 pathID %d", rel, fileID)
		bk.statFail[rel]++
		return 0, 0
	}
	return 0, nid // 都在 sharedassets1 里 → 本文件引用 fileID=0
}

// ---------------------------------------------------------------- 烘焙主流程

func (bk *assetBaker) ensureBaked(rel string) *assetSrc {
	if st, ok := bk.src[rel]; ok {
		return st
	}
	st := &assetSrc{rel: rel, state: 1, ids: map[int64]int64{}}
	bk.src[rel] = st
	ext := strings.ToLower(filepath.Ext(rel))
	if sk := os.Getenv("OBUILD_BAKE_SKIP"); sk != "" {
		for _, sub := range strings.Split(sk, ",") {
			if sub != "" && strings.Contains(rel, sub) {
				st.state = 2
				return st
			}
		}
	}
	if only := os.Getenv("OBUILD_BAKE_ONLY"); only != "" {
		allow := false
		for _, sub := range strings.Split(only, ",") {
			if sub != "" && strings.Contains(rel, sub) {
				allow = true
			}
		}
		if !allow {
			st.state = 2
			return st
		}
	}
	if filt := os.Getenv("OBUILD_BAKE_EXT"); filt != "" {
		allow := false
		for _, e := range strings.Split(filt, ",") {
			if strings.EqualFold(strings.TrimSpace(e), ext) || strings.EqualFold(strings.TrimSpace(e), strings.TrimPrefix(ext, ".")) {
				allow = true
			}
		}
		if !allow {
			st.state = 2
			return st
		}
	}
	abs := filepath.Join(bk.project, filepath.FromSlash(rel))
	switch ext {
	case ".prefab", ".asset", ".mat", ".anim", ".controller", ".overridecontroller", ".physicmaterial", ".physicsmaterial2d", ".rendertexture", ".guiskin", ".fontsettings", ".lighting":
		docs, err := parseUnityYAML(abs)
		if err != nil || len(docs) == 0 {
			bk.warnf("%s：解析失败或为空（%v）", rel, err)
			break
		}
		st.docs = docs
		for _, d := range docs {
			st.ids[d.FileID] = bk.newID()
		}
		for i, d := range docs {
			bk.encodeAssetDoc(st, i, d)
		}
	case ".png", ".jpg", ".jpeg":
		bk.bakeTextureFile(st, abs, rel)
	case ".ttf", ".otf":
		bk.bakeFontFile(st, abs, rel)
	case ".shader":
		bk.bakeShaderFile(st, abs, rel)
	case ".ogg":
		bk.bakeAudioFile(st, abs, rel)
	case ".txt", ".bytes", ".json", ".csv", ".xml":
		// TextAsset(49)：m_Name + m_Script；Unity 导入器约定 pathID 4900000
		raw, rerr := os.ReadFile(abs)
		if rerr != nil {
			bk.warnf("文本资产读取失败 %s：%v", rel, rerr)
			break
		}
		tree := &yVal{Map: map[string]*yVal{
			"m_Name":   {Scal: baseNameNoExt(rel), IsScal: true},
			"m_Script": {Scal: string(raw), IsScal: true},
		}}
		data, eerr := encodeBuiltin(49, tree)
		if eerr != nil {
			bk.warnf("%s：TextAsset 序列化失败：%v", rel, eerr)
			break
		}
		id := bk.newID()
		st.ids[4900000] = id
		bk.f.Objects = append(bk.f.Objects, sfObject{PathID: id, TypeIdx: bk.typeFor(49, ""), Data: data})
		bk.nObjects++
	case ".cginc", ".hlsl", ".compute":
		bk.warnf("着色器包含文件 %s 未烘焙", rel)
	default:
		bk.warnf("资产类型 %s 未支持：%s", ext, rel)
	}
	st.state = 2
	return st
}

// typeFor：为 sharedassets1 取（或注册）类型表项
func (bk *assetBaker) typeFor(cid int32, cn string) int32 {
	key := strconv.Itoa(int(cid))
	if cid == 114 {
		key = "114|" + cn
	}
	if idx, ok := bk.typeIdx[key]; ok {
		return idx
	}
	t := sfType{ClassID: cid, ScriptIndex: -1}
	if cid == 114 {
		// 脚本表项 → sharedassets0.assets（externals[1] → fileID 2）
		if _, have := bk.scripts[cn]; !have {
			if _, ok := bk.nb.scriptID[cn]; !ok {
				pid := int64(1000 + len(bk.nb.scriptOrd) + 1)
				bk.nb.scriptID[cn] = pid
				bk.nb.scriptOrd = append(bk.nb.scriptOrd, cn)
			}
			bk.f.Scripts = append(bk.f.Scripts, sfScriptRef{FileIdx: assetsFileID_Shared0, PathID: bk.nb.scriptID[cn]})
			bk.scripts[cn] = int16(len(bk.f.Scripts) - 1)
		}
		t.ScriptIndex = bk.scripts[cn]
		if g := bk.nb.scriptGuidForClass(cn); len(g) == 32 {
			if gb, err := hex.DecodeString(g); err == nil {
				copy(t.ScriptID[:], gb)
			}
		}
	}
	if h, ok := sfClassHash[cid]; ok {
		t.Hash = hex16(h)
	}
	idx := int32(len(bk.f.Types))
	bk.f.Types = append(bk.f.Types, t)
	bk.typeIdx[key] = idx
	return idx
}

// guessSubAsset：YAML 资产里由编辑器运行时生成的子对象局部 fileID（如 TMP_FontAsset 的图集材质
// m_sharedMaterial: 9056220077363271217）在 .asset 文本里没有锚点。这里按“唯一的 Material 子文档”兜底。
func (bk *assetBaker) guessSubAsset(st *assetSrc) (int64, bool) {
	if st == nil || len(st.docs) == 0 {
		return 0, false
	}
	var mats []*yDoc
	for _, d := range st.docs {
		if d.ClassID == 21 {
			mats = append(mats, d)
		}
	}
	if len(mats) == 1 {
		if id, ok := st.ids[mats[0].FileID]; ok {
			return id, true
		}
	}
	return 0, false
}

func (bk *assetBaker) mapID(st *assetSrc, srcID int64) int64 {
	if srcID == 0 {
		return 0
	}
	if nid, ok := st.ids[srcID]; ok {
		return nid
	}
	bk.warnf("%s：本地引用 pathID %d 不存在", st.rel, srcID)
	return 0
}

// encodeAssetDoc：把一个源文档编码成 sharedassets1 的对象
func (bk *assetBaker) encodeAssetDoc(st *assetSrc, index int, d *yDoc) {
	if d.ClassID == 1001 { // 嵌套 PrefabInstance：预留（当前资产集合里没有）
		bk.warnf("%s：跳过 PrefabInstance 文档 %d", st.rel, d.FileID)
		return
	}
	// 安装钩子（保存恢复，支持递归烘焙）
	oldRef, oldLocal := gRefHook, gLocalHook
	gRefHook = bk.bakeExternal
	gLocalHook = func(pid int64) int64 { return bk.mapID(st, pid) }
	defer func() { gRefHook, gLocalHook = oldRef, oldLocal }()

	if d.ClassID == 114 {
		bk.encodeMonoBehaviour(st, d)
		return
	}
	if d.ClassID == 28 {
		bk.encodeTextureFromYAML(st, d)
		return
	}
	data, err := encodeBuiltin(int32(d.ClassID), yDocTree(d))
	if err != nil {
		bk.warnf("%s：类 %d(%s) 序列化失败：%v", st.rel, d.ClassID, d.Kind, err)
		return
	}
	tid := bk.typeFor(int32(d.ClassID), "")
	bk.f.Objects = append(bk.f.Objects, sfObject{PathID: st.ids[d.FileID], TypeIdx: tid, Data: data})
	bk.nObjects++
}

func (bk *assetBaker) encodeMonoBehaviour(st *assetSrc, d *yDoc) {
	cn := bk.nb.mbClassName(d)
	if cn == "" {
		bk.warnf("%s：MonoBehaviour %d 的脚本 guid 无法映射到类", st.rel, d.FileID)
		return
	}
	cn, tl := bk.nb.resolveClass(cn)
	if tl == nil {
		bk.warnf("%s：脚本类 %s 无字段布局", st.rel, cn)
		return
	}
	var b binBuf
	b.pptr(0, bk.mapID(st, yamlRefID(d.kv["m_GameObject"])))
	if yamlBool(d.kv["m_Enabled"]) {
		b.u8(1)
	} else {
		b.u8(0)
	}
	b.pad4()
	if _, ok := bk.nb.scriptID[cn]; !ok {
		pid := int64(1000 + len(bk.nb.scriptOrd) + 1)
		bk.nb.scriptID[cn] = pid
		bk.nb.scriptOrd = append(bk.nb.scriptOrd, cn)
	}
	b.pptr(assetsFileID_Shared0, bk.nb.scriptID[cn])
	b.str(d.kv["m_Name"])
	tree := yDocTree(d)
	if tree == nil || tree.Map == nil {
		tree = &yVal{Map: map[string]*yVal{}}
	}
	mbTraceCur = cn
	if err := bk.nb.writeManagedFields(&b, tl, tree, 0); err != nil {
		bk.warnf("%s：脚本 %s 序列化失败：%v", st.rel, cn, err)
		return
	}
	tid := bk.typeFor(114, cn)
	data := b.Bytes()
	if pad := os.Getenv("OBUILD_DBG_PAD"); pad != "" {
		if n, err := strconv.Atoi(pad); err == nil && n > 0 && strings.EqualFold(filepath.Ext(st.rel), ".asset") {
			data = append(data, make([]byte, n)...)
		}
	}
	if pad := os.Getenv("OBUILD_DBG_PAD_ALL"); pad != "" {
		if n, err := strconv.Atoi(pad); err == nil && n > 0 {
			data = append(data, make([]byte, n)...)
		}
	}
	bk.f.Objects = append(bk.f.Objects, sfObject{PathID: st.ids[d.FileID], TypeIdx: tid, Data: data})
	bk.nObjects++
	bk.objlog(st.rel, 114, cn, st.ids[d.FileID], len(data))
}

// ---------------------------------------------------------------- Texture2D

// encodeTexture2D：按 2022.3 的 Texture2D(28) 布局写对象：
//   - image data 留空（TypelessData size=0），真正像素数据写进 sharedassets1.assets.resS（与播放器构建产物一致）
//   - m_StreamData = {offset, size, path:"sharedassets1.assets.resS"}
func (bk *assetBaker) encodeTexture2D(name string, w, h int, format int32, raw []byte, colorSpace int32) []byte {
	off := uint64(bk.resS.Len())
	bk.resS.Write(raw)
	var b binBuf
	b.str(name)                    // m_Name
	b.i32(4)                       // m_ForcedFallbackFormat
	b.u8(0)                        // m_DownscaleFallback
	b.u8(0)                        // m_IsAlphaChannelOptional
	ttAlign4(&b)
	b.i32(int32(w))                // m_Width
	b.i32(int32(h))                // m_Height
	b.u32(uint32(len(raw)))        // m_CompleteImageSize
	b.i32(0)                       // m_MipsStripped
	b.i32(format)                  // m_TextureFormat
	b.i32(1)                       // m_MipCount
	b.u8(0)                        // m_IsReadable
	b.u8(0)                        // m_IsPreProcessed
	b.u8(0)                        // m_IgnoreMipmapLimit
	ttAlign4(&b)
	b.str("")                      // m_MipmapLimitGroupName
	b.u8(0)                        // m_StreamingMipmaps
	ttAlign4(&b)
	b.i32(0)                       // m_StreamingMipmapsPriority
	ttAlign4(&b)
	b.i32(1)                       // m_ImageCount
	b.i32(2)                       // m_TextureDimension (Tex2D)
	// GLTextureSettings(24B)
	b.i32(1)                       // m_FilterMode: Bilinear
	b.i32(1)                       // m_Aniso
	b.u32(0)                       // m_MipBias (float 0)
	b.i32(0)                       // m_WrapU: Repeat
	b.i32(0)                       // m_WrapV
	b.i32(0)                       // m_WrapW
	b.i32(0)                       // m_LightmapFormat
	b.i32(colorSpace)              // m_ColorSpace
	ttAlign4(&b)
	b.i32(0)                       // m_PlatformBlob (vector size 0)
	ttAlign4(&b)
	b.i32(0)                       // TypelessData image data: size 0（数据在 .resS）
	b.u64(off)                     // m_StreamData.offset
	b.u32(uint32(len(raw)))        // m_StreamData.size
	stream := bk.streamName
	if stream == "" {
		stream = "sharedassets1.assets.resS"
	}
	b.str(stream) // m_StreamData.path
	return b.Bytes()
}

func (bk *assetBaker) bakeTextureFile(st *assetSrc, abs, rel string) {
	raw, err := os.ReadFile(abs)
	if err != nil {
		bk.warnf("贴图读取失败 %s：%v", rel, err)
		return
	}
	img, _, derr := image.Decode(bytes.NewReader(raw))
	if derr != nil {
		bk.warnf("贴图解码失败 %s：%v", rel, derr)
		return
	}
	bnd := img.Bounds()
	w, h := bnd.Dx(), bnd.Dy()
	if w <= 0 || h <= 0 || w > 8192 || h > 8192 {
		bk.warnf("贴图尺寸异常 %s：%dx%d", rel, w, h)
		return
	}
	out := make([]byte, 0, w*h*4)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.NRGBAModel.Convert(img.At(bnd.Min.X+x, bnd.Min.Y+y)).(color.NRGBA)
			out = append(out, c.R, c.G, c.B, c.A)
		}
	}
	name := strings.TrimSuffix(filepath.Base(rel), filepath.Ext(rel))
	if name == "RCS_Color" {
		name = ""
	}
	data := bk.encodeTexture2D(name, w, h, 4, out, 0) // RGBA32
	id := bk.newID()
	st.ids[2800000] = id
	tid := bk.typeFor(28, "")
	bk.f.Objects = append(bk.f.Objects, sfObject{PathID: id, TypeIdx: tid, Data: data})
	bk.nObjects++
}

// bakeFontFile：把 .ttf/.otf 烘成 Font(128) 对象 + 其默认材质（GUI/Text Shader, 21），
// pathID 沿用 Unity 导入器约定：Font=12800000、默认材质=2100000（场景/prefab 引用即指向这两个 id）。
func (bk *assetBaker) bakeFontFile(st *assetSrc, abs, rel string) {
	raw, err := os.ReadFile(abs)
	if err != nil || len(raw) == 0 {
		bk.warnf("字体读取失败 %s：%v", rel, err)
		return
	}
	name := strings.TrimSuffix(filepath.Base(rel), filepath.Ext(rel))
	fontSize := 16
	pad := 1
	renderMode := 0
	useLegacy := false
	roundAdv := true
	var names []string
	if mb, rerr := os.ReadFile(abs + ".meta"); rerr == nil {
		ms := string(mb)
		if n := findMetaInt(ms, "fontSize"); n > 0 {
			fontSize = n
		}
		if n := findMetaInt(ms, "characterPadding"); n >= 0 {
			pad = n
		}
		if n := findMetaInt(ms, "fontRenderingMode"); n >= 0 {
			renderMode = n
		}
		if n := findMetaInt(ms, "useLegacyBoundsCalculation"); n >= 0 {
			useLegacy = n != 0
		}
		if n := findMetaInt(ms, "shouldRoundAdvanceValue"); n >= 0 {
			roundAdv = n != 0
		}
		// fontNames: 后紧跟的 "- xxx" 行
		lines := strings.Split(ms, "\n")
		for i := 0; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == "fontNames:" {
				for j := i + 1; j < len(lines); j++ {
					t := strings.TrimSpace(lines[j])
					if strings.HasPrefix(t, "- ") {
						names = append(names, strings.TrimSpace(strings.TrimPrefix(t, "- ")))
					} else {
						break
					}
				}
				break
			}
		}
	}
	fontID := bk.newID()
	matID := bk.newID()
	st.ids[12800000] = fontID
	st.ids[2100000] = matID

	oldRef, oldLocal := gRefHook, gLocalHook
	gRefHook = bk.bakeExternal
	gLocalHook = func(pid int64) int64 { return bk.mapID(st, pid) }
	defer func() { gRefHook, gLocalHook = oldRef, oldLocal }()

	ys := func(s string) *yVal { return &yVal{Scal: s, IsScal: true} }
	// 默认材质：GUI/Text Shader（unity default resources 10101）
	mtree := &yVal{Map: map[string]*yVal{
		"m_Name": ys(name),
		"m_Shader": {Map: map[string]*yVal{
			"fileID": ys("10101"),
			"guid":   ys(guidDefaultRes),
		}},
		"m_LightmapFlags":  ys("4"),
		"m_CustomRenderQueue": ys("-1"),
		"m_SavedProperties": {Map: map[string]*yVal{
			"m_Floats": {Seq: []*yVal{
				{Map: map[string]*yVal{"_ColorMask": ys("15")}},
			}},
		}},
	}}
	mdata, merr := encodeBuiltin(21, mtree)
	if merr != nil {
		bk.warnf("字体 %s：默认材质序列化失败：%v", rel, merr)
	} else {
		mtid := bk.typeFor(21, "")
		bk.f.Objects = append(bk.f.Objects, sfObject{PathID: matID, TypeIdx: mtid, Data: mdata})
		bk.nObjects++
	}
	// Font 对象
	fnames := &yVal{Seq: []*yVal{}}
	for _, n := range names {
		fnames.Seq = append(fnames.Seq, ys(n))
	}
	ftree := &yVal{Map: map[string]*yVal{
		"m_Name":                       ys(name),
		"m_LineSpacing":                ys("0"),
		"m_DefaultMaterial":            {Map: map[string]*yVal{"fileID": ys("2100000")}},
		"m_FontSize":                   ys(strconv.Itoa(fontSize)),
		"m_Texture":                    {Map: map[string]*yVal{"fileID": ys("0")}},
		"m_AsciiStartOffset":           ys("0"),
		"m_Tracking":                   ys("1"),
		"m_CharacterSpacing":           ys("0"),
		"m_CharacterPadding":           ys(strconv.Itoa(pad)),
		"m_ConvertCase":                ys("-2"),
		"m_CharacterRects":             {Seq: []*yVal{}},
		"m_KerningValues":              {Seq: []*yVal{}},
		"m_PixelScale":                 ys("0.1"),
		"m_FontData":                   {Raw: raw},
		"m_Ascent":                     ys("0"),
		"m_Descent":                    ys("0"),
		"m_DefaultStyle":               ys("0"),
		"m_FontNames":                  fnames,
		"m_FallbackFonts":              {Seq: []*yVal{}},
		"m_FontRenderingMode":          ys(strconv.Itoa(renderMode)),
		"m_UseLegacyBoundsCalculation": ys(boolScal(useLegacy)),
		"m_ShouldRoundAdvanceValue":    ys(boolScal(roundAdv)),
	}}
	fdata, ferr := encodeBuiltin(128, ftree)
	if ferr != nil {
		bk.warnf("字体 %s：Font 序列化失败：%v", rel, ferr)
		return
	}
	ftid := bk.typeFor(128, "")
	bk.f.Objects = append(bk.f.Objects, sfObject{PathID: fontID, TypeIdx: ftid, Data: fdata})
	bk.nObjects++
}

func boolScal(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// findMetaInt：从 .meta 文本里取 "key: N" 的整数
func findMetaInt(meta, key string) int {
	for _, ln := range strings.Split(meta, "\n") {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, key+":") {
			v := strings.TrimSpace(strings.TrimPrefix(t, key+":"))
			if n, err := strconv.Atoi(v); err == nil {
				return n
			}
		}
	}
	return -1
}

// encodeTextureFromYAML：.asset 文件里内嵌的 Texture2D（TMP SDF 图集）。YAML 的 image data 是 16 进制
// 原始像素，这里搬到 .resS 并写成标准流式 Texture2D。
func (bk *assetBaker) encodeTextureFromYAML(st *assetSrc, d *yDoc) {
	tree := yDocTree(d)
	if tree == nil || tree.Map == nil {
		bk.warnf("%s：Texture2D %d 无 YAML 内容", st.rel, d.FileID)
		return
	}
	w := int(yInt(tree.get("m_Width"), 0))
	h := int(yInt(tree.get("m_Height"), 0))
	format := int32(yInt(tree.get("m_TextureFormat"), 4))
	cs := int32(yInt(tree.get("m_ColorSpace"), 0))
	hexStr := ""
	if td := tree.get("_typelessdata"); td != nil && td.IsScal {
		hexStr = strings.TrimSpace(td.Scal)
	}
	raw, derr := hex.DecodeString(hexStr)
	if derr != nil || len(raw) == 0 {
		// 退化为空图（不崩）
		b := w
		if b <= 0 {
			b = 4
		}
		hh := h
		if hh <= 0 {
			hh = 4
		}
		raw = make([]byte, b*hh*4)
		w, h, format = b, hh, 4
	}
	data := bk.encodeTexture2D(d.kv["m_Name"], w, h, format, raw, cs)
	tid := bk.typeFor(28, "")
	bk.f.Objects = append(bk.f.Objects, sfObject{PathID: st.ids[d.FileID], TypeIdx: tid, Data: data})
	bk.nObjects++
}

// writeTo：把 sharedassets1.assets 与 .resS 落盘
func (bk *assetBaker) writeTo(dataDir string) error {
	if err := os.WriteFile(filepath.Join(dataDir, "sharedassets1.assets"), bk.f.Bytes(), 0o644); err != nil {
		return err
	}
	resS := filepath.Join(dataDir, "sharedassets1.assets.resS")
	if bk.resS.Len() > 0 {
		if err := os.WriteFile(resS, bk.resS.Bytes(), 0o644); err != nil {
			return err
		}
	} else {
		_ = os.Remove(resS)
	}
	audio := filepath.Join(dataDir, "sharedassets1.assets.resource")
	if bk.audioRes.Len() > 0 {
		if err := os.WriteFile(audio, bk.audioRes.Bytes(), 0o644); err != nil {
			return err
		}
	} else {
		_ = os.Remove(audio)
	}
	return nil
}

var _ = binary.LittleEndian

//go:embed shader_stub.bin
var shaderStubPayload []byte
// ---------------------------------------------------------------- Shader（无 shader 编译器 → 名称化占位 Shader 对象）


const shaderStubOrigName = "TextMeshPro/Mobile/Distance Field Overlay"

var (
	shaderStubMu    sync.Mutex
	shaderStubCache = map[string][]byte{}
	shaderNameRe    = regexp.MustCompile(`(?m)^\s*Shader\s+"([^"]+)"`)
)

// shaderStubFor：把内嵌的 2022.3 原生 Shader(48) 负载里的名字替换成目标名（保留解析表单与已编译 blob）
func shaderStubFor(name string) ([]byte, error) {
	shaderStubMu.Lock()
	defer shaderStubMu.Unlock()
	if b, ok := shaderStubCache[name]; ok {
		return b, nil
	}
	strs, _, err := ttLocateStrings(48, shaderStubPayload)
	if err != nil {
		return nil, err
	}
	var out []byte
	done := false
	for _, sp := range strs {
		if sp.Name == "m_Name" && sp.Len == len(shaderStubOrigName) && string(shaderStubPayload[sp.Start:sp.Start+sp.Len]) == shaderStubOrigName {
			segEnd := sp.Start + sp.Len
			for (segEnd-sp.Start+4)%4 != 0 {
				segEnd++
			}
			out = append(out, shaderStubPayload[:sp.Start-4]...)
			var l4 [4]byte
			binary.LittleEndian.PutUint32(l4[:], uint32(len(name)))
			out = append(out, l4[:]...)
			out = append(out, name...)
			for len(out)%4 != 0 {
				out = append(out, 0)
			}
			out = append(out, shaderStubPayload[segEnd:]...)
			done = true
			break
		}
	}
	if !done {
		return append([]byte(nil), shaderStubPayload...), nil
	}
	shaderStubCache[name] = out
	return out, nil
}

var (
	shaderPayloadMu    sync.Mutex
	shaderPayloadCache = map[string][]byte{}
)

// bakeShaderFile：.shader → Shader(48)（pathID 4800000，Unity 导入器约定）
func (bk *assetBaker) bakeShaderFile(st *assetSrc, abs, rel string) {
	raw, err := os.ReadFile(abs)
	if err != nil {
		bk.warnf("着色器读取失败 %s：%v", rel, err)
		return
	}
	name := ""
	if m := shaderNameRe.FindSubmatch(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))); len(m) == 2 {
		name = string(m[1])
	}
	if name == "" {
		bk.warnf("着色器缺少 Shader \"名称\"：%s", rel)
		return
	}
	var data []byte
	realOK := false
	shaderPayloadMu.Lock()
	if cached, ok := shaderPayloadCache[abs]; ok {
		data = cached
		realOK = true
	}
	shaderPayloadMu.Unlock()
	if data == nil && os.Getenv("OBUILD_SHADER_STUB") == "" && bk.runtimeData != "" {
		sh, perr := parseShaderLab(string(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))))
		if perr == nil && sh != nil && sh.Name == name {
			res, berr := buildRealShaderPayload(sh, abs, bk.runtimeData, func(f string, a ...interface{}) {
				if os.Getenv("OBUILD_SHADER_LOG") != "" {
					fmt.Printf("    [着色器编译] "+f+"\n", a...)
				}
			})
			if berr == nil {
				data = res.Payload
				realOK = true
				shaderPayloadMu.Lock()
				shaderPayloadCache[abs] = data
				shaderPayloadMu.Unlock()
				if os.Getenv("OBUILD_SHADER_LOG") != "" {
					fmt.Printf("    [着色器编译] %s：真实编译 %d 变体，%d 字节，用时 %v\n", name, res.VariantCnt, len(data), res.CompileTime)
				}
			} else {
				bk.warnf("着色器真实编译失败，回退占位 %s：%v", rel, berr)
			}
		} else if perr != nil {
			bk.warnf("ShaderLab 解析失败，回退占位 %s：%v", rel, perr)
		} else {
			bk.warnf("ShaderLab 解析名称不一致，回退占位 %s", rel)
		}
	}
	if data == nil {
		data, err = shaderStubFor(name)
		if err != nil {
			bk.warnf("着色器占位编码失败 %s：%v", rel, err)
			return
		}
	}
	_ = realOK
	id := bk.newID()
	st.ids[4800000] = id
	bk.f.Objects = append(bk.f.Objects, sfObject{PathID: id, TypeIdx: bk.typeFor(48, ""), Data: data})
	bk.nObjects++
	bk.objlog(rel, 48, "Shader:"+name, id, len(data))
}
