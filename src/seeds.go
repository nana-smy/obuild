package main

// 内嵌的播放器 playerdata 骨架（Unity 2022.3.62 引擎级默认设置：globalgamemanagers 的系统设置对象、
// globalgamemanagers.assets 的默认资源）。构建时不再需要外部 --playerdata-template：
// 骨架里的 PlayerSettings / BuildSettings 场景表 / ResourceManager 容器都会被按本工程改写，
// 场景、资源、脚本、资产全部由 obuild 从工程源码原生写出。

import (
	_ "embed"
	"os"
	"path/filepath"
)

var (
	//go:embed seeds/globalgamemanagers.bin
	seedGlobalGameManagers []byte
	//go:embed seeds/globalgamemanagers.assets.bin
	seedGlobalGameManagersAssets []byte
	//go:embed seeds/globalgamemanagers.assets.resS.bin
	seedGlobalGameManagersAssetsResS []byte
)

// materializePlayerdataSeeds：把内嵌骨架落到 <Data>/
func materializePlayerdataSeeds(dataDir string) error {
	for _, f := range []struct {
		name string
		data []byte
	}{
		{"globalgamemanagers", seedGlobalGameManagers},
		{"globalgamemanagers.assets", seedGlobalGameManagersAssets},
		{"globalgamemanagers.assets.resS", seedGlobalGameManagersAssetsResS},
	} {
		if err := os.WriteFile(filepath.Join(dataDir, f.name), f.data, 0o644); err != nil {
			return err
		}
	}
	return nil
}
