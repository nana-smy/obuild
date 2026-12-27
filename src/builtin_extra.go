package main

// 自产 Resources/unity_builtin_extra（玩家格式 SerializedFile，平台 StandaloneLinux64，无 TypeTree）。
// 工程数据里对内置额外资源的引用集中在少量内置 Shader 上（Sprites/Default、UI/Default、Standard 等）；
// 这里用 Shader(48) 占位负载按内置 pathID 写出这些对象，不再依赖任何外部模板工程的资源文件。

import (
	"os"
	"path/filepath"
)

// 内置 extra 资源 pathID → 名称（Unity 2022.3 固定表）
var builtinExtraShaders = []struct {
	PathID int64
	Name   string
}{
	{6, "Legacy Shaders/VertexLit"},
	{7, "Legacy Shaders/Diffuse"},
	{19, "Hidden/Internal-StencilWrite"},
	{46, "Standard"},
	{62, "Hidden/Internal-DepthNormalsTexture"},
	{64, "Hidden/Internal-ScreenSpaceShadows"},
	{65, "Hidden/Internal-CombineDepthNormals"},
	{66, "Hidden/BlitCopy"},
	{67, "Hidden/BlitCopyDepth"},
	{68, "Hidden/ConvertTexture"},
	{69, "Hidden/Internal-DeferredShading"},
	{74, "Hidden/Internal-DeferredReflections"},
	{75, "Hidden/Internal-MotionVectors"},
	{102, "Hidden/Internal-Flare"},
	{105, "Hidden/Internal-Halo"},
	{107, "Hidden/BlitCopyWithDepth"},
	{109, "Hidden/BlitToDepth"},
	{110, "Hidden/BlitToDepth_MSAA"},
	{111, "Hidden/BlitCopyHDRTonemap"},
	{113, "Hidden/Internal-DebugPattern"},
	{9000, "Hidden/Internal-GUITextureClip"},
	{9001, "Hidden/Internal-GUITextureClipText"},
	{9002, "Hidden/Internal-GUITexture"},
	{9003, "Hidden/Internal-GUITextureBlit"},
	{9004, "Hidden/Internal-GUIRoundedRect"},
	{9007, "Hidden/Internal-GUIRoundedRectWithColorPerBorder"},
	{9100, "Hidden/Internal-UIRDefault"},
	{9101, "Hidden/Internal-UIRAtlasBlitCopy"},
	{9102, "Hidden/Internal-UIRDefaultWorld"},
	{10752, "Unlit/Texture"},
	{10753, "Sprites/Default"},
	{10757, "Sprites/Mask"},
	{10770, "UI/Default"},
	{10783, "UI/DefaultETC1"},
	{15104, "Hidden/CubeBlur"},
	{15105, "Hidden/CubeCopy"},
	{15106, "Hidden/CubeBlend"},
	{15304, "Hidden/VR/BlitTexArraySlice"},
	{15308, "Hidden/Internal-ODSWorldTexture"},
	{15309, "Hidden/Internal-CubemapToEquirect"},
	{15312, "Hidden/VR/BlitFromTex2DToTexArraySlice"},
	{16000, "Hidden/VideoComposite"},
	{16001, "Hidden/VideoDecode"},
	{17000, "Hidden/Compositing"},
	{19011, "Hidden/TextCore/Distance Field SSD"},
}

func writeBuiltinExtra(dataDir, ver string) (int64, error) {
	w := &sfFileWriter{UnityVersion: ver, Platform: 19}
	t48 := sfType{ClassID: 48, ScriptIndex: -1}
	if h, ok := sfClassHash[48]; ok {
		t48.Hash = hex16(h)
	}
	w.Types = append(w.Types, t48)
	for _, e := range builtinExtraShaders {
		payload, err := shaderStubFor(e.Name)
		if err != nil {
			return 0, err
		}
		w.Objects = append(w.Objects, sfObject{PathID: e.PathID, TypeIdx: 0, Data: payload})
	}
	b := w.Bytes()
	dst := filepath.Join(dataDir, "Resources", "unity_builtin_extra")
	if err := os.WriteFile(dst, b, 0o644); err != nil {
		return 0, err
	}
	return int64(len(b)), nil
}