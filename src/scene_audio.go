package main

// 音频资产烘焙：.ogg → 解码为 PCM16 → 打包成 FMOD FSB5 单子音（codec=PCM16）写入资源流；
// AudioClip(83) 里记录 m_Resource{m_Source: 所属 .assets 文件名, m_Offset, m_Size} 与格式参数。
// 说明：Unity 播放器自 Unity 5 起把 AudioClip 的音频数据存成 FSB5 音库（不是裸 Ogg），
// FMOD 的 FSB5 Vorbis 又剥了 Ogg 层、无法直接由现成 Ogg 拼出，因此这里采用 FSB5 PCM16 路线。
// FSB5 头/子音头位域依据公开逆向资料（FSB5 60 字节头 + 8 字节位打包子音头，PCM16 codec=2）。

import (
	"bytes"
	"crypto/md5"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/jfreymuth/oggvorbis"
)

// fsbToolDir：Unity 自带的 FSBTool 目录（Data/Tools/FSBTool，内含 libogg/libvorbis 与 FMOD FSBank 编码器），
// 由 main 在定位运行时后赋值；空串时退回纯 Go 解码 + 自写 FSB5 PCM16。
var fsbToolDir string

var (
	audioEncMu    sync.Mutex
	audioEncCache = map[string]*encodedAudio{}
)

type encodedAudio struct {
	fsb        []byte
	channels   int
	rate       int
	frames     int64
	compFormat int // AudioClip.m_CompressionFormat（0=PCM 1=Vorbis）
}

// parseFSB5Header：从 FSB5 头/子音头取 codec、声道、采样率、采样帧数
func parseFSB5Header(fsb []byte) (codec, ch, sr int, frames int64, ok bool) {
	if len(fsb) < 68 || string(fsb[:4]) != "FSB5" {
		return 0, 0, 0, 0, false
	}
	codec = int(binary.LittleEndian.Uint32(fsb[24:28]))
	sub := binary.LittleEndian.Uint64(fsb[60:68])
	idx := int((sub >> 1) & 0xF)
	if idx >= len(fsb5Rates) {
		return 0, 0, 0, 0, false
	}
	sr = fsb5Rates[idx]
	ch = int((sub>>5)&1) + 1
	frames = int64(sub >> 34)
	return codec, ch, sr, frames, true
}

// FSB5 采样率枚举表（4 bit 索引）
var fsb5Rates = []int{4000, 8000, 11000, 11025, 16000, 22050, 24000, 32000, 44100, 48000}

func fsb5RateIndex(sr int) int {
	for i, r := range fsb5Rates {
		if r == sr {
			return i
		}
	}
	return -1
}

// buildFSB5PCM16：单个 PCM16 子音的 FSB5 音库
func buildFSB5PCM16(pcm []byte, sr, ch int, frames int64) ([]byte, error) {
	idx := fsb5RateIndex(sr)
	if idx < 0 {
		return nil, fmt.Errorf("FSB5 不支持的采样率 %d", sr)
	}
	if ch < 1 || ch > 2 {
		return nil, fmt.Errorf("FSB5 PCM16 暂只写单声道/立体声（%d 声道）", ch)
	}
	// 8 字节位打包子音头：bit0=0(无扩展字段) | bits1-4=采样率索引 | bit5=声道-1 | bits6-33=数据区偏移(16B 单位)=0 | bits34-63=采样帧数
	var sub [8]byte
	v := uint64(idx&0xF)<<1 | uint64((ch-1)&1)<<5 | (uint64(frames)&0x3FFFFFFF)<<34
	binary.LittleEndian.PutUint64(sub[:], v)

	h := make([]byte, 60)
	copy(h[0:4], "FSB5")
	lePut32 := func(off int, x uint32) { binary.LittleEndian.PutUint32(h[off:], x) }
	lePut32(4, 1)                 // subVersion = 1
	lePut32(8, 1)                 // numSubSounds
	lePut32(12, uint32(len(sub))) // headerChunkSize
	lePut32(16, 0)                // namesChunkSize
	lePut32(20, uint32(len(pcm))) // dataChunkSize
	lePut32(24, 2)                // dataFormat = PCM16
	lePut32(28, 0)                // dataFormatVersion
	lePut32(32, 0)                // mode
	// 36..43 compatibilityHash=0, 44..59 guid 待填
	// guid = md5(子音头块 + guid 全零的头)
	md := md5.New()
	md.Write(sub[:])
	md.Write(h)
	copy(h[44:60], md.Sum(nil))

	out := make([]byte, 0, len(h)+len(sub)+32+len(pcm))
	out = append(out, h...)
	out = append(out, sub[:]...)
	for len(out)%32 != 0 {
		out = append(out, 0)
	}
	out = append(out, pcm...)
	return out, nil
}

type audioDecodeResult struct {
	channels int
	rate     int
	frames   int64
	pcm      []byte
}

// decodeOggToPCM16：用纯 Go 的 Vorbis 解码器把 .ogg 解成交错 PCM16LE
func decodeOggToPCM16(raw []byte) (*audioDecodeResult, error) {
	rd, err := oggvorbis.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	ch := rd.Channels()
	if ch < 1 || ch > 2 {
		return nil, fmt.Errorf("声道数 %d 不支持", ch)
	}
	res := &audioDecodeResult{channels: ch, rate: rd.SampleRate()}
	buf := make([]float32, 8192*ch)
	var out bytes.Buffer
	out.Grow(int(rd.Length()) * ch * 2)
	var tmp [2]byte
	total := 0
	for {
		n, rerr := rd.Read(buf)
		if n > 0 {
			for _, f := range buf[:n] {
				v := f
				if v > 1 {
					v = 1
				} else if v < -1 {
					v = -1
				}
				iv := int16(v * 32767)
				binary.LittleEndian.PutUint16(tmp[:], uint16(iv))
				out.Write(tmp[:])
			}
			total += n
		}
		if rerr != nil {
			break
		}
	}
	res.frames = int64(total / ch)
	res.pcm = out.Bytes()
	return res, nil
}

// encodeAudioFile：优先用 Unity 自带 FSBTool 把 .ogg 编成与官方构建一致的 FSB5(Vorbis)；
// 没有 FSBTool 时退回纯 Go 解码 + 自写 FSB5(PCM16)。
func encodeAudioFile(abs string) (*encodedAudio, error) {
	audioEncMu.Lock()
	if ea, ok := audioEncCache[abs]; ok {
		audioEncMu.Unlock()
		return ea, nil
	}
	audioEncMu.Unlock()

	var ea *encodedAudio
	if fsbToolDir != "" {
		tool := filepath.Join(fsbToolDir, "FSBTool")
		if st, serr := os.Stat(tool); serr == nil && !st.IsDir() {
			tmpDir, terr := os.MkdirTemp("", "obuild-fsb-*")
			if terr == nil {
				outPath := filepath.Join(tmpDir, "out.fsb")
				cacheDir := filepath.Join(tmpDir, "cache")
				_ = os.MkdirAll(cacheDir, 0o755)
				cmd := exec.Command(tool,
					"-i", abs, "-o", outPath,
					"-l", fsbToolDir, "-h", cacheDir,
					"-c", "vorbis", "-C", "fsb", "-q", "70")
				out, rerr := cmd.CombinedOutput()
				if rerr == nil {
					if fsb, rferr := os.ReadFile(outPath); rferr == nil {
						if codec, ch, sr, frames, ok := parseFSB5Header(fsb); ok && sr > 0 {
							cf := 0
							if codec == 15 { // FMOD_SOUND_FORMAT_VORBIS
								cf = 1
							} else if codec != 2 { // PCM16
								ok = false
							}
							if ok {
								ea = &encodedAudio{fsb: fsb, channels: ch, rate: sr, frames: frames, compFormat: cf}
							}
						}
					}
				} else {
					_ = out
				}
				_ = os.RemoveAll(tmpDir)
			}
		}
	}
	if ea == nil {
		raw, err := os.ReadFile(abs)
		if err != nil {
			return nil, err
		}
		dec, derr := decodeOggToPCM16(raw)
		if derr != nil {
			return nil, derr
		}
		fsb, ferr := buildFSB5PCM16(dec.pcm, dec.rate, dec.channels, dec.frames)
		if ferr != nil {
			return nil, ferr
		}
		ea = &encodedAudio{fsb: fsb, channels: dec.channels, rate: dec.rate, frames: dec.frames, compFormat: 0}
	}
	audioEncMu.Lock()
	audioEncCache[abs] = ea
	audioEncMu.Unlock()
	return ea, nil
}

// bakeAudioFile：.ogg → AudioClip(83)，pathID 用 Unity 导入器约定 8300000
func (bk *assetBaker) bakeAudioFile(st *assetSrc, abs, rel string) {
	if !strings.HasSuffix(strings.ToLower(rel), ".ogg") {
		bk.warnf("音频格式未支持（仅 Ogg Vorbis）：%s", rel)
		return
	}
	ea, err := encodeAudioFile(abs)
	if err != nil {
		bk.warnf("音频编码失败 %s：%v", rel, err)
		return
	}
	length := float32(0)
	if ea.rate > 0 {
		length = float32(float64(ea.frames) / float64(ea.rate))
	}
	off := uint64(bk.audioRes.Len())
	bk.audioRes.Write(ea.fsb)
	name := baseNameNoExt(rel)
	tree := &yVal{Map: map[string]*yVal{
		"m_Name":             {Scal: name, IsScal: true},
		"m_LoadType":         {Scal: "0", IsScal: true}, // DecompressOnLoad
		"m_Channels":         {Scal: strconv.Itoa(ea.channels), IsScal: true},
		"m_Frequency":        {Scal: strconv.Itoa(ea.rate), IsScal: true},
		"m_BitsPerSample":    {Scal: "16", IsScal: true},
		"m_Length":           {Scal: strconv.FormatFloat(float64(length), 'g', -1, 32), IsScal: true},
		"m_IsTrackerFormat":  {Scal: "0", IsScal: true},
		"m_Ambisonic":        {Scal: "0", IsScal: true},
		"m_SubsoundIndex":    {Scal: "0", IsScal: true},
		"m_PreloadAudioData": {Scal: "1", IsScal: true},
		"m_LoadInBackground": {Scal: "0", IsScal: true},
		"m_Legacy3D":         {Scal: "0", IsScal: true},
		"m_Resource": {Map: map[string]*yVal{
			"m_Source": {Scal: bk.audioResName + ".resource", IsScal: true},
			"m_Offset": {Scal: strconv.FormatUint(off, 10), IsScal: true},
			"m_Size":   {Scal: strconv.FormatUint(uint64(len(ea.fsb)), 10), IsScal: true},
		}},
		"m_CompressionFormat": {Scal: strconv.Itoa(ea.compFormat), IsScal: true},
	}}
	data, eerr := encodeBuiltin(83, tree)
	if eerr != nil {
		bk.warnf("%s：AudioClip 序列化失败：%v", rel, eerr)
		return
	}
	id := bk.newID()
	st.ids[8300000] = id
	bk.f.Objects = append(bk.f.Objects, sfObject{PathID: id, TypeIdx: bk.typeFor(83, ""), Data: data})
	bk.nObjects++
	bk.objlog(rel, 83, "AudioClip:"+name, id, len(data))
}

func baseNameNoExt(rel string) string {
	p := strings.LastIndexAny(rel, "/\\")
	b := rel
	if p >= 0 {
		b = rel[p+1:]
	}
	if i := strings.LastIndex(b, "."); i > 0 {
		return b[:i]
	}
	return b
}