package main

// globalgamemanagers 中原生对象（PlayerSettings / ResourceManager 等）的字段级改写：
// 改写单个对象负载后重建对象表与数据区，其他对象原样保留。

import (
	"encoding/binary"
	"fmt"
	"os"
	"sort"
)

type strPatchRange struct {
	start int
	end   int
	val   string
}

// rewriteSFObject 打开 path（SerializedFile v22），把 pathID 对象的负载交给 fn 重建并写回
func rewriteSFObject(path string, pathID int64, fn func(pl []byte) ([]byte, error)) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(raw) < 1216 {
		return fmt.Errorf("%s 太短", path)
	}
	if ver := beU32(raw, 8); ver != 22 {
		return fmt.Errorf("%s 版本 %d，改写器只支持 22", path, ver)
	}
	dataOffset := beI64(raw, 32)
	tblOff, entries := findObjectTable(raw, dataOffset, int64(len(raw))-dataOffset)
	if tblOff < 0 {
		return fmt.Errorf("%s 找不到对象表", path)
	}
	idx := -1
	for i, e := range entries {
		if e.pathID == pathID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("%s 中找不到 pathID=%d 的对象", path, pathID)
	}
	e := entries[idx]
	oldPay := raw[dataOffset+e.relStart : dataOffset+e.relStart+e.size]
	newPay, err := fn(oldPay)
	if err != nil {
		return err
	}
	var data []byte
	newRel := make([]int64, len(entries))
	newSize := make([]int64, len(entries))
	for i, en := range entries {
		for len(data)%8 != 0 {
			data = append(data, 0)
		}
		var body []byte
		if i == idx {
			body = newPay
		} else {
			body = raw[dataOffset+en.relStart : dataOffset+en.relStart+en.size]
		}
		newRel[i] = int64(len(data))
		newSize[i] = int64(len(body))
		data = append(data, body...)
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
	return os.WriteFile(path, out, 0o644)
}

// patchGpmStrings 改写 SerializedFile 里 pathID 对象的若干 string 字段（按 typetree 定位）
func patchGpmStrings(path string, classID int32, pathID int64, patches map[string]string) error {
	return rewriteSFObject(path, pathID, func(pl []byte) ([]byte, error) {
		strs, used, err := ttLocateStrings(classID, pl)
		if err != nil {
			return nil, fmt.Errorf("解析对象失败: %w", err)
		}
		if used != len(pl) {
			return nil, fmt.Errorf("对象解析长度 %d != %d", used, len(pl))
		}
		var ranges []strPatchRange
		for _, sp := range strs {
			nv, ok := patches[sp.Name]
			if !ok {
				continue
			}
			end := sp.Start + sp.Len
			for (end-sp.Start+4)%4 != 0 {
				end++
			}
			if end > len(pl) {
				end = len(pl)
			}
			ranges = append(ranges, strPatchRange{start: sp.Start - 4, end: end, val: nv})
		}
		if len(ranges) == 0 {
			return pl, nil
		}
		sort.Slice(ranges, func(i, j int) bool { return ranges[i].start < ranges[j].start })
		var newPay []byte
		cur := 0
		for _, rg := range ranges {
			if rg.start < cur {
				return nil, fmt.Errorf("字符串区间重叠")
			}
			newPay = append(newPay, pl[cur:rg.start]...)
			var l4 [4]byte
			binary.LittleEndian.PutUint32(l4[:], uint32(len(rg.val)))
			newPay = append(newPay, l4[:]...)
			newPay = append(newPay, rg.val...)
			for len(newPay)%4 != 0 {
				newPay = append(newPay, 0)
			}
			cur = rg.end
		}
		newPay = append(newPay, pl[cur:]...)
		return newPay, nil
	})
}

// resContainerEntry：resources.assets 里的一条资源索引（key 小写相对路径，不含扩展名）
type resContainerEntry struct {
	Key    string
	FileID int32
	PathID int64
}

// patchGpmResourceManager 重写 ResourceManager(147, pathID 13) 的 m_Container（m_DependentAssets 清空）
func patchGpmResourceManager(path string, entries []resContainerEntry) error {
	return rewriteSFObject(path, 13, func(pl []byte) ([]byte, error) {
		var b binBuf
		b.u32(uint32(len(entries)))
		for _, e := range entries {
			b.str(e.Key)
			b.i32(e.FileID)
			b.i64(e.PathID)
		}
		b.u32(0) // m_DependentAssets: 空
		return b.Bytes(), nil
	})
}
