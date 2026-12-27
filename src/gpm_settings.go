package main

// 用工程 ProjectSettings/*.asset 重新生成 globalgamemanagers 中的引擎级设置对象
// （InputManager/TagManager/AudioManager/TimeManager/Physics/Physics2D/Quality/Graphics/NavMesh/ClusterInput/VFX），
// 不再沿用内嵌骨架的默认值：每个对象按 typetree 重新序列化后替换同 pathID 的种子对象。

import (
	"fmt"
	"os"
	"path/filepath"
)

type gpmSettingSpec struct {
	File     string
	ClassID  int32
	PathID   int64
}

var gpmSettingSpecs = []gpmSettingSpec{
	{"InputManager.asset", 13, 2},
	{"TagManager.asset", 78, 3},
	{"AudioManager.asset", 11, 4},
	{"GraphicsSettings.asset", 30, 7},
	{"TimeManager.asset", 5, 8},
	{"DynamicsManager.asset", 55, 10},
	{"QualitySettings.asset", 47, 12},
	{"NavMeshAreas.asset", 126, 14},
	{"Physics2DSettings.asset", 19, 15},
	{"ClusterInputManager.asset", 236, 16},
	{"VFXManager.asset", 937362698, 20},
}

// rebuildGpmSettings 返回成功列表与失败说明
func rebuildGpmSettings(gpmPath, projectDir string) ([]string, []string) {
	var done, failed []string
	for _, sp := range gpmSettingSpecs {
		p := filepath.Join(projectDir, "ProjectSettings", sp.File)
		if _, err := os.Stat(p); err != nil {
			continue
		}
		docs, err := parseUnityYAML(p)
		if err != nil || len(docs) == 0 {
			failed = append(failed, fmt.Sprintf("%s: 解析失败 %v", sp.File, err))
			continue
		}
		d := docs[0]
		if int(d.ClassID) != int(sp.ClassID) {
			failed = append(failed, fmt.Sprintf("%s: 类 %d != %d", sp.File, d.ClassID, sp.ClassID))
			continue
		}
		data, err := encodeBuiltin(sp.ClassID, yDocTree(d))
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s: 序列化失败 %v", sp.File, err))
			continue
		}
		if err := rewriteSFObject(gpmPath, sp.PathID, func([]byte) ([]byte, error) { return data, nil }); err != nil {
			failed = append(failed, fmt.Sprintf("%s: 写回失败 %v", sp.File, err))
			continue
		}
		done = append(done, sp.File)
	}
	return done, failed
}
