package main

// DLL 脚本识别：场景/prefab 里 m_Script 指向插件 DLL（如 UnityEngine.UI.dll、Unity.TextMeshPro.dll）时，
// YAML 里只有 {fileID, guid}，fileID＝编辑器按类名算出的 32 位哈希（不可逆）。
// 这里用“字段指纹”反查类：把工程里所有 YAML 文档中同一 (guid,fileID) 的 MonoBehaviour 字段集合，
// 与对应 DLL 的字段布局（layout dumper）逐一做子集匹配，取最具体的候选类。
// 结果用于：MonoBehaviour 字段序列化、MonoScript 的 m_ClassName/m_Namespace/m_AssemblyName。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type dllScriptKey struct {
	Guid   string
	FileID int64
}

// dllScriptIndex：扫描结果
type dllScriptIndex struct {
	GuidToDLL map[string]string           // dll guid → dll 文件名（不含 .dll）
	Docs      map[dllScriptKey][][]string // (guid,fileID) → 各文档的顶层字段集合（已去掉 MonoBehaviour 基字段）
	GOByDoc   map[dllScriptKey][]string   // 每个文档所属 GameObject 的 m_Name（同序，判别同名类用）
	SpreadXY  map[dllScriptKey][2]float64 // 场景文档：所在布局容器子级 RectTransform 的 x/y 离散度累计（判别横/竖布局组）
	SceneDocs map[dllScriptKey]int        // 在 .unity 场景文件里直接出现的次数
}

var mbBaseKeys = map[string]bool{
	"m_ObjectHideFlags": true, "m_CorrespondingSourceObject": true, "m_PrefabInstance": true,
	"m_PrefabAsset": true, "m_GameObject": true, "m_Enabled": true, "m_EditorHideFlags": true,
	"m_Script": true, "m_Name": true, "m_EditorClassIdentifier": true,
}

// parseStoreRef：从 "{fileID: N, guid: G, type: 3}" 取出 fileID 与 guid
func parseStoreRef(s string) (int64, string) {
	const fk = "fileID:"
	i := strings.Index(s, fk)
	if i < 0 {
		return 0, ""
	}
	rest := strings.TrimSpace(s[i+len(fk):])
	j := strings.IndexAny(rest, ",}")
	fidStr := strings.TrimSpace(rest[:j])
	fid := yamlInt(fidStr, 0)
	guid := ""
	if k := strings.Index(s, "guid:"); k >= 0 {
		g := strings.TrimSpace(s[k+5:])
		if m := strings.IndexAny(g, ",}"); m >= 0 {
			g = g[:m]
		}
		guid = strings.TrimSpace(g)
	}
	return fid, guid
}

// collectDLLScriptRefs：扫 Assets 下的 *.dll.meta 得到 dll guid 表，再扫所有 YAML 资源收集 DLL 脚本引用
func collectDLLScriptRefs(project string) (*dllScriptIndex, error) {
	idx := &dllScriptIndex{GuidToDLL: map[string]string{}, Docs: map[dllScriptKey][][]string{}, GOByDoc: map[dllScriptKey][]string{}, SpreadXY: map[dllScriptKey][2]float64{}, SceneDocs: map[dllScriptKey]int{}}
	assets := filepath.Join(project, "Assets")
	_ = filepath.WalkDir(assets, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".dll.meta") {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		for _, ln := range strings.Split(string(b), "\n") {
			ln = strings.TrimSpace(ln)
			if strings.HasPrefix(ln, "guid:") {
				g := strings.TrimSpace(strings.TrimPrefix(ln, "guid:"))
				idx.GuidToDLL[g] = strings.TrimSuffix(name, ".dll.meta")
				break
			}
		}
		return nil
	})
	if len(idx.GuidToDLL) == 0 {
		return idx, nil
	}
	exts := map[string]bool{".unity": true, ".prefab": true, ".asset": true, ".mat": true, ".anim": true, ".controller": true, ".mask": true, ".overrideController": true}
	_ = filepath.WalkDir(assets, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if !exts[strings.ToLower(filepath.Ext(d.Name()))] {
			return nil
		}
		raw, rerr := os.ReadFile(path)
		if rerr != nil || !strings.Contains(string(raw), "m_Script") {
			return nil
		}
		docs, perr := parseUnityYAML(path)
		if perr != nil {
			return nil
		}
		isScene := strings.ToLower(filepath.Ext(d.Name())) == ".unity"
		goName := map[int64]string{}
		byID := map[int64]*yDoc{}
		for _, d := range docs {
			byID[d.FileID] = d
			if d.ClassID == 1 {
				goName[d.FileID] = d.kv["m_Name"]
			}
		}
		for _, d := range docs {
			if d.ClassID != 114 {
				continue
			}
			sv, ok := d.kv["m_Script"]
			if !ok {
				continue
			}
			fid, guid := parseStoreRef(sv)
			if _, isDLL := idx.GuidToDLL[guid]; !isDLL {
				continue
			}
			key := dllScriptKey{Guid: guid, FileID: fid}
			extra := make([]string, 0, len(d.keys)+len(d.blocks))
			seenK := map[string]bool{}
			for _, k := range d.keys {
				if !mbBaseKeys[k] && !seenK[k] {
					extra = append(extra, k)
					seenK[k] = true
				}
			}
			// 块序列字段（m_StyleList: 后跟 "- ..."）在 kv 里没有值，只登记在 blocks；同样参与指纹
			for k := range d.blocks {
				if !mbBaseKeys[k] && !seenK[k] {
					extra = append(extra, k)
					seenK[k] = true
				}
			}
			idx.Docs[key] = append(idx.Docs[key], extra)
			gid := yamlRefID(d.kv["m_GameObject"])
			idx.GOByDoc[key] = append(idx.GOByDoc[key], goName[gid])
			if isScene {
				idx.SceneDocs[key]++
				if sp := layoutSpread(byID, gid); sp[0] != 0 || sp[1] != 0 {
					cur := idx.SpreadXY[key]
					cur[0] += sp[0]
					cur[1] += sp[1]
					idx.SpreadXY[key] = cur
				}
			}
		}
		return nil
	})
	return idx, nil
}

type tieGroup struct {
	key     dllScriptKey
	dllName string
	tied    []string
}

// dllScriptResolution：解析结果
type dllScriptResolution struct {
	ClassByKey map[dllScriptKey]string // → 完整类名（namespace.Class）
	AsmByClass map[string]string       // 类名 → 程序集名（MonoScript.m_AssemblyName）
	Unresolved []string
	Ambiguous  []string
	Debug      map[string]string
	tieGroups  []tieGroup
}

// layoutSpread：MB 所在 GameObject 的 RectTransform 下子级的 anchoredPosition 离散度（x 向 / y 向）
func layoutSpread(byID map[int64]*yDoc, goID int64) [2]float64 {
	var out [2]float64
	gobj := byID[goID]
	if gobj == nil {
		return out
	}
	var rt *yDoc
	if items, ok := blockItems(gobj, "m_Component"); ok {
		for _, it := range items {
			cid := yamlRefID(it)
			if c := byID[cid]; c != nil && c.ClassID == 224 {
				rt = c
				break
			}
		}
	}
	if rt == nil {
		return out
	}
	items, ok := blockItems(rt, "m_Children")
	if !ok || len(items) < 2 {
		return out
	}
	var xs, ys []float64
	for _, it := range items {
		c := byID[yamlRefID(it)]
		if c == nil {
			continue
		}
		ap := c.kv["m_AnchoredPosition"]
		xs = append(xs, yamlNum(ap, "x", 0))
		ys = append(ys, yamlNum(ap, "y", 0))
	}
	if len(xs) < 2 {
		return out
	}
	spread := func(v []float64) float64 {
		mn, mx := v[0], v[0]
		for _, x := range v {
			if x < mn {
				mn = x
			}
			if x > mx {
				mx = x
			}
		}
		return mx - mn
	}
	return [2]float64{spread(xs), spread(ys)}
}

// resolveDLLScripts：字段指纹匹配
func resolveDLLScripts(layouts *layoutMap, idx *dllScriptIndex) *dllScriptResolution {
	res := &dllScriptResolution{ClassByKey: map[dllScriptKey]string{}, AsmByClass: map[string]string{}, Debug: map[string]string{}}
	if idx == nil || len(idx.Docs) == 0 || layouts == nil {
		return res
	}
	// 按程序集分组候选
	byAsm := map[string][]string{}
	for name, tl := range layouts.Types {
		if tl == nil || !(tl.MB || tl.SO) {
			continue
		}
		byAsm[tl.Asm] = append(byAsm[tl.Asm], name)
	}
	fieldSet := func(tl *typeLayout) map[string]bool {
		m := make(map[string]bool, len(tl.Fields))
		for _, f := range tl.Fields {
			m[f.Name] = true
		}
		return m
	}
	for key, docSets := range idx.Docs {
		dllName := idx.GuidToDLL[key.Guid]
		asm := ""
		for name, tl := range layouts.Types {
			if tl != nil && tl.MB && strings.EqualFold(tl.Asm, dllName) {
				asm = tl.Asm
				_ = name
				break
			}
		}
		if asm == "" {
			asm = dllName
		}
		cands := byAsm[asm]
		if len(cands) == 0 {
			// 程序集名与文件名不一致：退而求其次，在所有插件程序集里找（排除 Assembly-CSharp）
			for a, lst := range byAsm {
				if strings.HasPrefix(a, "UnityEngine.UI") || strings.HasPrefix(a, "Unity.TextMeshPro") || a == dllName {
					cands = append(cands, lst...)
				}
			}
		}
		// 每个文档取最匹配的候选（字段集是文档字段集超集、字段数最少者）
		vote := map[string]int{}
		for _, extra := range docSets {
			if len(extra) == 0 {
				continue
			}
			var best string
			bestN := 1 << 30
			tie := false
			for _, cn := range cands {
				tl := layouts.Types[cn]
				fs := fieldSet(tl)
				ok := true
				for _, k := range extra {
					if !fs[k] {
						ok = false
						break
					}
				}
				if !ok {
					continue
				}
				n := len(tl.Fields)
				if n < bestN {
					best, bestN, tie = cn, n, false
				} else if n == bestN && cn != best {
					tie = true
				}
			}
			if best == "" {
				continue
			}
			if tie {
				// 字段集完全相同的同族类：先按 GameObject 名、再按布局方向几何判别；仍不能分则留给后处理
				var tied []string
				for _, cn := range cands {
					if len(layouts.Types[cn].Fields) != bestN {
						continue
					}
					fs := fieldSet(layouts.Types[cn])
					ok := true
					for _, k := range extra {
						if !fs[k] {
							ok = false
							break
						}
					}
					if ok {
						tied = append(tied, cn)
					}
				}
				if pick := pickByName(tied, idx.GOByDoc[key]); pick != "" {
					vote[pick]++
					continue
				}
				if pick := pickByLayoutDir(tied, idx.SpreadXY[key]); pick != "" {
					vote[pick]++
					continue
				}
				vote["?"+strings.Join(tied, "|")]++
				continue
			}
			vote[best]++
		}
		// 以票数最高者为结果；有冲突则记 ambiguous
		top, topN := "", 0
		for cn, n := range vote {
			if n > topN {
				top, topN = cn, n
			}
		}
		if top == "" {
			res.Unresolved = append(res.Unresolved, fmt.Sprintf("%s:fileID=%d(%s)", key.Guid, key.FileID, dllName))
			if os.Getenv("OBUILD_DBG_DLLSCRIPTS") != "" {
				fmt.Printf("    [DBG] %s:fileID=%d dll=%s asm=%s cands=%d docs=%d\n", key.Guid, key.FileID, dllName, asm, len(cands), len(docSets))
				for i, ds := range docSets {
					if i > 2 { break }
					fmt.Printf("      doc[%d] n=%d: %v\n", i, len(ds), ds)
				}
				for _, cn := range cands {
					tl := layouts.Types[cn]
					if tl == nil { continue }
					if os.Getenv("OBUILD_DBG_DLLSCRIPTS") == "2" {
						var names []string
						for _, f := range tl.Fields { names = append(names, f.Name) }
						fmt.Printf("      cand %s: %v\n", cn, names)
					}
				}
			}
			continue
		}
		if strings.HasPrefix(top, "?") {
			tied := strings.Split(top[1:], "|")
			// 同族同字段集的其余类：用“工程内出现次数”作先验（常用的类给出现次数多的 fileID）
			res.tieGroups = append(res.tieGroups, tieGroup{key: key, dllName: dllName, tied: tied})
			res.Ambiguous = append(res.Ambiguous, fmt.Sprintf("%s:fileID=%d → %s", dllName, key.FileID, top[1:]))
			continue
		}
		if len(vote) > 1 {
			res.Debug[fmt.Sprintf("%s:%d", dllName, key.FileID)] = fmt.Sprintf("votes=%v → %s", vote, top)
		}
		res.ClassByKey[key] = top
		res.AsmByClass[top] = layouts.Types[top].Asm
	}
	resolveTieGroups(res, layouts, idx)
	return res
}

// resolveTieGroups：同字段集同族类（Shadow/Outline、Horizontal/VerticalLayoutGroup）的全局消歧。
// 规则：同一组字段集相同的类在全工程里各出现 1 次以上 fileID 时，出现次数多的 fileID 给更常用的类（按类名序里的常用者：
// Shadow 比 Outline 常用、Horizontal/Vertical 不适用（已被几何消歧））。留下逐 key 标注，便于排查。
func resolveTieGroups(res *dllScriptResolution, layouts *layoutMap, idx *dllScriptIndex) {
	// 按 tied 集合分组
	groups := map[string][]tieGroup{}
	for _, tg := range res.tieGroups {
		sig := strings.Join(tg.tied, "|")
		groups[sig] = append(groups[sig], tg)
	}
	var still []string
	for sig, gs := range groups {
		tied := gs[0].tied
		// 仅处理“常用度先验”明确的一族：Shadow / Outline（Outline 派生自 Shadow，字段完全相同）
		if len(tied) == 2 {
			a, b := tied[0], tied[1]
			sa, sb := strings.HasSuffix(a, ".Shadow"), strings.HasSuffix(b, ".Shadow")
			oa, ob := strings.HasSuffix(a, ".Outline"), strings.HasSuffix(b, ".Outline")
			if (sa && ob) || (sb && oa) {
				shadowCls := a
				if sb {
					shadowCls = b
				}
				// 出现次数多（SceneDocs+总 Docs）的 fileID → Shadow，较少的 → Outline
				if len(gs) == 2 {
					n0 := len(idx.Docs[gs[0].key])
					n1 := len(idx.Docs[gs[1].key])
					shKey, olKey := gs[0].key, gs[1].key
					if n1 > n0 {
						shKey, olKey = gs[1].key, gs[0].key
					}
					shadowCls = shadowCls
					outlineCls := "UnityEngine.UI.Outline"
					if shadowCls != "UnityEngine.UI.Shadow" {
						// 非常规命名，跳过
					} else {
						res.ClassByKey[shKey] = "UnityEngine.UI.Shadow"
						res.ClassByKey[olKey] = outlineCls
						res.AsmByClass["UnityEngine.UI.Shadow"] = layouts.Types["UnityEngine.UI.Shadow"].Asm
						res.AsmByClass[outlineCls] = layouts.Types[outlineCls].Asm
						res.Debug[fmt.Sprintf("%s:%d", gs[0].dllName, gs[0].key.FileID)] = "tie-prior: Shadow(多)/Outline(少)"
						// 从 Ambiguous 里移除
						continue
					}
				}
			}
		}
		still = append(still, sig)
	}
	if len(still) > 0 {
		// 其余保持 Ambiguous 原样
		var keep []string
		for _, a := range res.Ambiguous {
			drop := false
			for _, tg := range res.tieGroups {
				if strings.Contains(a, fmt.Sprintf("fileID=%d →", tg.key.FileID)) {
					if _, ok := res.ClassByKey[tg.key]; ok {
						drop = true
					}
				}
			}
			if !drop {
				keep = append(keep, a)
			}
		}
		res.Ambiguous = keep
	} else {
		res.Ambiguous = nil
	}
}

// pickByLayoutDir：按容器子级坐标离散度区分 Horizontal/Vertical LayoutGroup
func pickByLayoutDir(tied []string, spread [2]float64) string {
	if spread[0] == 0 && spread[1] == 0 {
		return ""
	}
	want := "Horizontal"
	if spread[1] > spread[0] {
		want = "Vertical"
	}
	for _, cn := range tied {
		short := cn
		if i := strings.LastIndex(cn, "."); i >= 0 {
			short = cn[i+1:]
		}
		if short == want+"LayoutGroup" {
			return cn
		}
	}
	return ""
}

// pickByName：同字段集的多候选类按 GameObject 名判别（如 GameObject "Outline" ↔ UnityEngine.UI.Outline）
func pickByName(cands []string, goNames []string) string {
	for _, g := range goNames {
		gg := strings.ToLower(strings.TrimSpace(g))
		if gg == "" {
			continue
		}
		for _, cn := range cands {
			short := cn
			if i := strings.LastIndex(cn, "."); i >= 0 {
				short = cn[i+1:]
			}
			if gg == strings.ToLower(short) {
				return cn
			}
		}
	}
	return ""
}

// saveDLLScriptMap：落盘缓存（便于排查）
func saveDLLScriptMap(path string, res *dllScriptResolution, idx *dllScriptIndex) {
	type kv struct {
		Guid   string `json:"guid"`
		FileID int64  `json:"fileID"`
		DLL    string `json:"dll"`
		Class  string `json:"class"`
	}
	var list []kv
	for k, c := range res.ClassByKey {
		list = append(list, kv{Guid: k.Guid, FileID: k.FileID, DLL: idx.GuidToDLL[k.Guid], Class: c})
	}
	b, _ := json.MarshalIndent(map[string]any{"resolved": list, "unresolved": res.Unresolved, "ambiguous": res.Ambiguous, "votes": res.Debug}, "", "  ")
	_ = os.WriteFile(path, b, 0o644)
}
func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sortStrings(out)
	return out
}

func sortStrings(a []string) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j] < a[j-1]; j-- {
			a[j], a[j-1] = a[j-1], a[j]
		}
	}
}
