package main

// 场景烘焙（E 阶段的一套替代实现）：
//   1) 解析 .unity 的 YAML 子集 → 运行时场景计划 <Data>/obuild-scenes/<Scene>.obplan
//   2) 改写 globalgamemanagers 的 BuildSettings.scenes 场景表，把本工程的场景名写进播放器
//   3) 为场景表里的每个序号准备占位 levelN（复制模板 level0），加载后由注入的 SceneBootstrap 清空并按计划重建

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type yDoc struct {
	ClassID int
	FileID  int64
	Kind    string
	kv      map[string]string
	blocks  map[string][]string
	keys    []string
	lines   []string // 该文档原文各行（嵌套 YAML 树重建用，yDocTree）
}

// 计划里保留的 classID 白名单
var sceneWhitelist = map[int]bool{
	1: true, 4: true, 224: true, 114: true,
	20: true, 108: true, 223: true, 225: true,
	81: true, 82: true, 65: true, 135: true, 136: true, 54: true, 212: true,
}

func parseUnityYAML(path string) ([]*yDoc, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	var docs []*yDoc
	var cur *yDoc
	var lastKey string
	flush := func() {
		if cur != nil {
			docs = append(docs, cur)
			cur = nil
		}
	}
	for _, ln := range lines {
		if strings.HasPrefix(ln, "--- !u!") {
			flush()
			// --- !u!114 &1234
			rest := strings.TrimPrefix(ln, "--- !u!")
			fields := strings.Fields(rest)
			if len(fields) < 2 {
				continue
			}
			cid, _ := strconv.Atoi(fields[0])
			fid, _ := strconv.ParseInt(strings.TrimPrefix(fields[1], "&"), 10, 64)
			cur = &yDoc{ClassID: cid, FileID: fid, kv: map[string]string{}, blocks: map[string][]string{}}
			continue
		}
		if cur == nil {
			continue
		}
		if strings.HasPrefix(ln, "%") || strings.HasPrefix(ln, "---") {
			flush()
			continue
		}
		cur.lines = append(cur.lines, ln)
		if ln == "" || strings.TrimSpace(ln) == "" {
			continue
		}
		indent := len(ln) - len(strings.TrimLeft(ln, " "))
		if indent == 0 {
			// 顶层类型名，如 "GameObject:"
			cur.Kind = strings.TrimSuffix(strings.TrimSpace(ln), ":")
			lastKey = ""
			continue
		}
		if indent == 2 && !strings.HasPrefix(strings.TrimLeft(ln, " "), "- ") {
			body := ln[2:]
			if i := strings.Index(body, ": "); i >= 0 {
				k := strings.TrimSpace(body[:i])
				v := strings.TrimSpace(body[i+2:])
				cur.kv[k] = v
				cur.keys = append(cur.keys, k)
				lastKey = k
			} else if strings.HasSuffix(body, ":") {
				k := strings.TrimSpace(strings.TrimSuffix(body, ":"))
				lastKey = k
				if _, ok := cur.blocks[k]; !ok {
					cur.blocks[k] = []string{}
				}
			}
			continue
		}
		if lastKey != "" {
			// 块内容：数组项（"- xxx"）或嵌套结构；只保留数组项与原始行
			trimmed := strings.TrimSpace(ln)
			cur.blocks[lastKey] = append(cur.blocks[lastKey], trimmed)
		}
	}
	flush()
	return docs, nil
}

// buildScriptGuidMap：扫描 Assets 下 *.cs.meta 的 guid → 脚本文件名（类名约定）
func buildScriptGuidMap(project string) map[string]string {
	m := map[string]string{}
	assets := filepath.Join(project, "Assets")
	_ = filepath.WalkDir(assets, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".cs.meta") {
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
				m[g] = strings.TrimSuffix(name, ".cs.meta")
				break
			}
		}
		return nil
	})
	return m
}

func parseFileIDRef(v string) int64 {
	// {fileID: 123}
	i := strings.Index(v, "fileID:")
	if i < 0 {
		return 0
	}
	rest := strings.TrimSpace(v[i+7:])
	if j := strings.IndexAny(rest, ",}"); j >= 0 {
		rest = rest[:j]
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(rest), 10, 64)
	return n
}

type scenePlanStat struct {
	Scene          string
	GameObjects    int
	Transforms     int
	MonoBehaviours int
	MbpsAttached   int
	UnknownScripts int
	PrefabSkipped  int
	BuiltinKept    int
}

func writeScenePlan(docs []*yDoc, sceneName, outPath string, guidMap map[string]string) (*scenePlanStat, error) {
	st := &scenePlanStat{Scene: sceneName}
	var sb strings.Builder
	sb.WriteString("OBPLAN 1\n")
	sb.WriteString("NAME\t" + sceneName + "\n")
	writeDoc := func(d *yDoc, extraClass string) {
		sb.WriteString(fmt.Sprintf("OBJ\t%d\t%d\t%d\n", d.ClassID, d.FileID, parseFileIDRef(d.kv["m_GameObject"])))
		if extraClass != "" {
			sb.WriteString("K\tclass\t" + extraClass + "\n")
		}
		for _, k := range d.keys {
			if strings.HasPrefix(k, "m_Editor") || k == "m_ObjectHideFlags" || k == "m_CorrespondingSourceObject" ||
				k == "m_PrefabInstance" || k == "m_PrefabAsset" || k == "m_Script" {
				continue
			}
			v := strings.ReplaceAll(d.kv[k], "\t", " ")
			sb.WriteString("K\t" + k + "\t" + v + "\n")
		}
		keys := make([]string, 0, len(d.blocks))
		for k := range d.blocks {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			items := d.blocks[k]
			if len(items) == 0 {
				continue
			}
			sb.WriteString("B\t" + k + "\t" + strings.Join(items, "\x1f") + "\n")
		}
		sb.WriteString("END\n")
	}
	for _, d := range docs {
		if !sceneWhitelist[d.ClassID] {
			continue
		}
		if parseFileIDRef(d.kv["m_PrefabInstance"]) != 0 || parseFileIDRef(d.kv["m_CorrespondingSourceObject"]) != 0 {
			st.PrefabSkipped++
			continue
		}
		switch d.ClassID {
		case 1:
			st.GameObjects++
			writeDoc(d, "")
		case 4, 224:
			st.Transforms++
			writeDoc(d, "")
		case 114:
			st.MonoBehaviours++
			cls := "?"
			script := d.kv["m_Script"]
			if i := strings.Index(script, "guid:"); i >= 0 {
				rest := script[i+5:]
				if j := strings.IndexAny(rest, ",}"); j >= 0 {
					rest = rest[:j]
				}
				g := strings.TrimSpace(rest)
				if c, ok := guidMap[g]; ok {
					cls = c
					st.MbpsAttached++
				} else if strings.HasPrefix(g, "0000000000000000") {
					cls = "UnityEngine.UI" // 内置包脚本（非 Assembly-CSharp），运行时按类型名再试
				} else {
					st.UnknownScripts++
				}
			}
			writeDoc(d, cls)
		default:
			st.BuiltinKept++
			writeDoc(d, "")
		}
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return nil, err
	}
	return st, os.WriteFile(outPath, []byte(sb.String()), 0o644)
}

// ---------------- globalgamemanagers 的 BuildSettings.scenes 改写 ----------------

type bsEntry struct {
	pathID   int64
	relStart int64
	size     int64
	typeID   int32
}

func beU32(b []byte, off int) uint32 { return binary.BigEndian.Uint32(b[off:]) }
func beI64(b []byte, off int) int64  { return int64(binary.BigEndian.Uint64(b[off:])) }
func leU32(b []byte, off int) uint32 { return binary.LittleEndian.Uint32(b[off:]) }
func leI64(b []byte, off int) int64  { return int64(binary.LittleEndian.Uint64(b[off:])) }

func findObjectTable(raw []byte, dataOffset, dataLen int64) (int, []bsEntry) {
	metaStart := 52
	metaEnd := int(dataOffset)
	var best []bsEntry
	bestOff := -1
	for off := metaStart; off+24 <= metaEnd; off++ {
		if leI64(raw, off) != 1 || leI64(raw, off+8) != 0 {
			continue
		}
		n := leU32(raw, off+16)
		if n == 0 || int64(n) > dataLen {
			continue
		}
		var es []bsEntry
		cur := off
		prevEnd := int64(0)
		for cur+24 <= metaEnd {
			e := bsEntry{pathID: leI64(raw, cur), relStart: leI64(raw, cur+8), size: int64(leU32(raw, cur+16)), typeID: int32(leU32(raw, cur+20))}
			if e.pathID <= 0 || e.relStart < prevEnd || e.size < 0 || e.relStart+e.size > dataLen || e.relStart%4 != 0 {
				break
			}
			es = append(es, e)
			prevEnd = e.relStart + e.size
			cur += 24
		}
		if len(es) > len(best) && prevEnd <= dataLen && dataLen-prevEnd < 16 {
			best = es
			bestOff = off
		}
	}
	return bestOff, best
}

func parseUnityStringVec(pl []byte) ([]string, int, bool) {
	if len(pl) < 4 {
		return nil, 0, false
	}
	n := int(leU32(pl, 0))
	if n <= 0 || n > 4096 {
		return nil, 0, false
	}
	off := 4
	var out []string
	for i := 0; i < n; i++ {
		if off+4 > len(pl) {
			return nil, 0, false
		}
		l := int(leU32(pl, off))
		off += 4
		if l < 0 || l > 4096 || off+l > len(pl) {
			return nil, 0, false
		}
		out = append(out, string(pl[off:off+l]))
		off += l
		if off%4 != 0 {
			off += 4 - off%4
		}
	}
	return out, off, true
}

func encodeUnityStringVec(items []string) []byte {
	b := make([]byte, 0, 64)
	var tmp [4]byte
	binary.LittleEndian.PutUint32(tmp[:], uint32(len(items)))
	b = append(b, tmp[:]...)
	for _, s := range items {
		binary.LittleEndian.PutUint32(tmp[:], uint32(len(s)))
		b = append(b, tmp[:]...)
		b = append(b, s...)
		for len(b)%4 != 0 {
			b = append(b, 0)
		}
	}
	return b
}

// patchGlobalGamemanagers 返回模板原来的场景表（用于报告）
func patchGlobalGamemanagers(path string, scenePaths []string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(raw) < 1216 {
		return nil, fmt.Errorf("globalgamemanagers 太短")
	}
	version := beU32(raw, 8)
	if version != 22 {
		return nil, fmt.Errorf("globalgamemanagers 版本 %d，改写器只支持 22", version)
	}
	dataOffset := beI64(raw, 32)
	tblOff, entries := findObjectTable(raw, dataOffset, int64(len(raw))-dataOffset)
	if tblOff < 0 {
		return nil, fmt.Errorf("找不到对象表")
	}
	bsIdx := -1
	var oldScenes []string
	var vecEnd int
	for i, e := range entries {
		pl := raw[dataOffset+e.relStart : dataOffset+e.relStart+e.size]
		if sc, end, ok := parseUnityStringVec(pl); ok && len(sc) > 0 && strings.HasSuffix(sc[0], ".unity") {
			bsIdx = i
			oldScenes = sc
			vecEnd = end
			break
		}
	}
	if bsIdx < 0 {
		return nil, fmt.Errorf("找不到 BuildSettings 场景表对象")
	}
	// 重建数据区
	e := entries[bsIdx]
	oldPay := raw[dataOffset+e.relStart : dataOffset+e.relStart+e.size]
	tail := oldPay[vecEnd:]
	newPay := append(encodeUnityStringVec(scenePaths), tail...)
	var data []byte
	newRel := make([]int64, len(entries))
	newSize := make([]int64, len(entries))
	for i, en := range entries {
		for len(data)%8 != 0 {
			data = append(data, 0)
		}
		var pl []byte
		if i == bsIdx {
			pl = newPay
		} else {
			pl = raw[dataOffset+en.relStart : dataOffset+en.relStart+en.size]
		}
		newRel[i] = int64(len(data))
		newSize[i] = int64(len(pl))
		data = append(data, pl...)
	}
	for len(data)%8 != 0 {
		data = append(data, 0)
	}
	meta := make([]byte, dataOffset)
	copy(meta, raw[:dataOffset])
	for i := range entries {
		off := tblOff + i*24
		binary.LittleEndian.PutUint64(meta[off+8:], uint64(newRel[i]))
		binary.LittleEndian.PutUint32(meta[off+16:], uint32(newSize[i]))
	}
	out := make([]byte, 0, int(dataOffset)+len(data))
	out = append(out, meta...)
	out = append(out, data...)
	binary.BigEndian.PutUint64(out[24:], uint64(len(out)))
	return oldScenes, os.WriteFile(path, out, 0o644)
}

type sceneBakeResult struct {
	Native          bool                  `json:"native_serializedfile"`
	NativeDetail    []*nativeSceneResult  `json:"native_detail,omitempty"`
	NativeReason    string                `json:"native_fallback_reason,omitempty"`
	Scenes          []string         `json:"scenes"`
	TemplateTable   []string         `json:"template_scene_table"`
	GameObjects     int              `json:"game_objects"`
	Transforms      int              `json:"transforms"`
	MonoBehaviours  int              `json:"mono_behaviours"`
	ScriptsResolved int              `json:"scripts_resolved"`
	ScriptsUnknown  int              `json:"scripts_unknown"`
	PrefabsSkipped  int              `json:"prefab_objects_skipped"`
	Plans           []*scenePlanStat `json:"plans,omitempty"`
}

// bakeScenes：解析每个构建场景 → 写运行时计划；改写场景表；准备占位 levelN
func bakeScenes(project, dataDir string, scenes []string) (*sceneBakeResult, error) {
	res := &sceneBakeResult{Scenes: scenes}
	guidMap := buildScriptGuidMap(project)
	planDir := filepath.Join(dataDir, "obuild-scenes")
	_ = os.RemoveAll(planDir)
	if err := os.MkdirAll(planDir, 0o755); err != nil {
		return nil, err
	}
	var scenePaths []string
	for _, rel := range scenes {
		rel = filepath.ToSlash(rel)
		p := filepath.Join(project, filepath.FromSlash(rel))
		if _, err := os.Stat(p); err != nil {
			continue
		}
		docs, perr := parseUnityYAML(p)
		if perr != nil {
			return nil, perr
		}
		name := strings.TrimSuffix(filepath.Base(rel), ".unity")
		st, werr := writeScenePlan(docs, name, filepath.Join(planDir, name+".obplan"), guidMap)
		if werr != nil {
			return nil, werr
		}
		res.GameObjects += st.GameObjects
		res.Transforms += st.Transforms
		res.MonoBehaviours += st.MonoBehaviours
		res.ScriptsResolved += st.MbpsAttached
		res.ScriptsUnknown += st.UnknownScripts
		res.PrefabsSkipped += st.PrefabSkipped
		res.Plans = append(res.Plans, st)
		scenePaths = append(scenePaths, rel)
	}
	if len(scenePaths) == 0 {
		return res, nil
	}
	old, err := patchGlobalGamemanagers(filepath.Join(dataDir, "globalgamemanagers"), scenePaths)
	if err != nil {
		return nil, err
	}
	res.TemplateTable = old
	// 占位 levelN：复制 level0（加载后由 SceneBootstrap 清空重建）；多余的 level 删除
	lv0 := filepath.Join(dataDir, "level0")
	if _, err := os.Stat(lv0); err == nil {
		var existing []string
		ents, _ := os.ReadDir(dataDir)
		for _, e := range ents {
			n := e.Name()
			if strings.HasPrefix(n, "level") && !strings.Contains(n, ".") {
				existing = append(existing, n)
			}
		}
		for i := 0; i < len(scenePaths); i++ {
			dst := filepath.Join(dataDir, fmt.Sprintf("level%d", i))
			if i == 0 {
				continue
			}
			if _, cerr := copyFile(lv0, dst, 0o644); cerr != nil {
				return nil, cerr
			}
		}
		for _, n := range existing {
			idx, _ := strconv.Atoi(strings.TrimPrefix(n, "level"))
			if idx >= len(scenePaths) {
				_ = os.Remove(filepath.Join(dataDir, n))
			}
		}
	}
	return res, nil
}