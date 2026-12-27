package main

// Resources 系统：把 Assets/Resources/** 烘成自产的 resources.assets（+ .resS），
// 并把 资源路径 → 对象 写进 globalgamemanagers 的 ResourceManager(147) m_Container。

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// globalgamemanagers 的 externals 表：[1] globalgamemanagers.assets、[2] unity default resources、
// [3] unity_builtin_extra、[4] resources.assets、[5] sharedassets0.assets → 容器 PPtr 的 m_FileID=4
const ggmFileID_Resources = 4

type resourceEntry struct {
	Key    string // 小写相对路径，不含扩展名（Unity m_Container 约定）
	PathID int64
	FileID int32
	Rel    string
}

type resourcesResult struct {
	Entries   []resourceEntry
	Objects   int
	Sources   int
	ResSBytes int
	Assets    int
	Warns     int
}

// tryNativeResources：烘焙 Resources 目录。必须在写 sharedassets0.assets（MonoScript 表）之前调用，
// 因为它可能向 nb.scriptOrd 注册新的脚本类。
func tryNativeResources(project, dataDir string, nb *nativeBuilder) (*resourcesResult, error) {
	root := filepath.Join(project, "Assets", "Resources")
	res := &resourcesResult{}
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		return res, nil
	}
	var files []string
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(d.Name()), ".meta") {
			return nil
		}
		files = append(files, path)
		return nil
	})
	sort.Strings(files)

	bk := newAssetBaker(project, nb)
	bk.f = &sfFileWriter{
		UnityVersion: nb.version,
		Platform:     nb.platform,
		Externals:    assetExternalsAssets,
	}
	bk.nextID = 6000000
	bk.streamName = "resources.assets.resS"
	bk.audioResName = "resources.assets"

	for _, abs := range files {
		rel, rerr := filepath.Rel(project, abs)
		if rerr != nil {
			continue
		}
		rel = filepath.ToSlash(rel)
		sub := strings.TrimPrefix(rel, "Assets/Resources/")
		key := strings.ToLower(strings.TrimSuffix(sub, filepath.Ext(sub)))
		ext := strings.ToLower(filepath.Ext(sub))

		var mainID int64
		switch ext {
		case ".json", ".txt", ".bytes", ".csv", ".xml", ".fnt":
			// TextAsset(49)：m_Name + m_Script（文本内容）
			raw, err := os.ReadFile(abs)
			if err != nil {
				bk.warnf("文本读取失败 %s：%v", rel, err)
				continue
			}
			name := strings.TrimSuffix(filepath.Base(sub), filepath.Ext(sub))
			tree := &yVal{Map: map[string]*yVal{
				"m_Name":   {Scal: name, IsScal: true},
				"m_Script": {Scal: string(raw), IsScal: true},
			}}
			data, err := encodeBuiltin(49, tree)
			if err != nil {
				bk.warnf("%s：TextAsset 序列化失败：%v", rel, err)
				continue
			}
			id := bk.newID()
			bk.f.Objects = append(bk.f.Objects, sfObject{PathID: id, TypeIdx: bk.typeFor(49, ""), Data: data})
			bk.nObjects++
			mainID = id
		default:
			st := bk.ensureBaked(rel)
			if st == nil || st.state != 2 {
				continue
			}
			switch ext {
			case ".png", ".jpg", ".jpeg":
				mainID = st.ids[2800000]
			case ".ttf", ".otf":
				mainID = st.ids[12800000]
			case ".shader":
				mainID = st.ids[4800000]
			default:
				if len(st.docs) > 0 {
					// 主对象：优先 GameObject（prefab 根）/ MonoBehaviour（.asset ScriptableObject），否则首个文档
					pid := int64(0)
					for _, d := range st.docs {
						if d.ClassID == 1 || d.ClassID == 114 {
							pid = d.FileID
							break
						}
					}
					if pid == 0 {
						pid = st.docs[0].FileID
					}
					mainID = st.ids[pid]
				}
			}
		}
		res.Assets++
		if mainID == 0 {
			continue
		}
		res.Entries = append(res.Entries, resourceEntry{Key: key, PathID: mainID, FileID: ggmFileID_Resources, Rel: rel})
	}
	res.Objects = bk.nObjects
	res.Sources = len(bk.src) + len(res.Entries)
	res.ResSBytes = bk.resS.Len()
	res.Warns = bk.warnN

	if err := os.WriteFile(filepath.Join(dataDir, "resources.assets"), bk.f.Bytes(), 0o644); err != nil {
		return res, err
	}
	resSPath := filepath.Join(dataDir, "resources.assets.resS")
	if bk.resS.Len() > 0 {
		if err := os.WriteFile(resSPath, bk.resS.Bytes(), 0o644); err != nil {
			return res, err
		}
	} else {
		_ = os.Remove(resSPath)
	}
	// 音频字节流 → resources.assets.resource
	resAud := filepath.Join(dataDir, "resources.assets.resource")
	if bk.audioRes.Len() > 0 {
		if err := os.WriteFile(resAud, bk.audioRes.Bytes(), 0o644); err != nil {
			return res, err
		}
	} else {
		_ = os.Remove(resAud)
	}
	// ResourceManager 容器表
	ce := make([]resContainerEntry, 0, len(res.Entries))
	for _, e := range res.Entries {
		ce = append(ce, resContainerEntry{Key: e.Key, FileID: e.FileID, PathID: e.PathID})
	}
	if perr := patchGpmResourceManager(filepath.Join(dataDir, "globalgamemanagers"), ce); perr != nil {
		return res, fmt.Errorf("ResourceManager 改写失败: %w", perr)
	}
	_ = bytes.MinRead
	return res, nil
}