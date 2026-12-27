// shader_validate.go — LZ4 block 解压 + Shader(48) 负载自校验（在构建期确认生成的 blob 可被严格解析）。
package main

import (
	"encoding/binary"
	"fmt"
	"strconv"
)

func lz4DecompressBlock(src []byte, rawLen int) ([]byte, error) {
	out := make([]byte, 0, rawLen)
	i := 0
	n := len(src)
	for i < n {
		tok := src[i]
		i++
		litLen := int(tok >> 4)
		if litLen == 15 {
			for i < n {
				b := src[i]
				i++
				litLen += int(b)
				if b != 255 {
					break
				}
			}
		}
		if i+litLen > n {
			return nil, fmt.Errorf("lz4 字面量越界")
		}
		out = append(out, src[i:i+litLen]...)
		i += litLen
		if i >= n {
			break
		}
		if i+2 > n {
			return nil, fmt.Errorf("lz4 offset 越界")
		}
		off := int(binary.LittleEndian.Uint16(src[i:]))
		i += 2
		if off == 0 || off > len(out) {
			return nil, fmt.Errorf("lz4 偏移非法 %d", off)
		}
		ml := int(tok & 0x0F)
		if ml == 15 {
			for i < n {
				b := src[i]
				i++
				ml += int(b)
				if b != 255 {
					break
				}
			}
		}
		ml += 4
		for k := 0; k < ml; k++ {
			out = append(out, out[len(out)-off])
		}
	}
	if len(out) != rawLen {
		return nil, fmt.Errorf("lz4 解压长度 %d != 期望 %d", len(out), rawLen)
	}
	return out, nil
}

func seqToBytes(v *yVal) []byte {
	if v == nil {
		return nil
	}
	if v.Raw != nil {
		return v.Raw
	}
	out := make([]byte, 0, len(v.Seq))
	for _, e := range v.Seq {
		n, _ := strconv.Atoi(e.Scal)
		out = append(out, byte(n))
	}
	return out
}

type blobReader struct {
	b []byte
	p int
}

func (r *blobReader) i32() (int, error) {
	if r.p+4 > len(r.b) {
		return 0, fmt.Errorf("越界 at %d", r.p)
	}
	v := int(int32(binary.LittleEndian.Uint32(r.b[r.p:])))
	r.p += 4
	return v, nil
}
func (r *blobReader) align4() {
	for r.p%4 != 0 {
		r.p++
	}
}
func (r *blobReader) str() (string, error) {
	n, err := r.i32()
	if err != nil {
		return "", err
	}
	if n < 0 || r.p+n > len(r.b) {
		return "", fmt.Errorf("字符串越界 n=%d at %d", n, r.p)
	}
	s := string(r.b[r.p : r.p+n])
	r.p += n
	r.align4()
	return s, nil
}

func validateProgramEntry(e []byte) error {
	r := &blobReader{b: e}
	ver, err := r.i32()
	if err != nil {
		return err
	}
	if ver != shaderBlobVersion {
		return fmt.Errorf("版本 %d", ver)
	}
	if _, err := r.i32(); err != nil { return err } // gpu type
	for i := 0; i < 4; i++ {
		if _, err := r.i32(); err != nil { return err }
	}
	nkw, err := r.i32()
	if err != nil { return err }
	for i := 0; i < nkw; i++ {
		if _, err := r.str(); err != nil { return err }
	}
	sz, err := r.i32()
	if err != nil { return err }
	if sz < 0 || r.p+sz > len(r.b) { return fmt.Errorf("程序长度非法 %d", sz) }
	r.p += sz
	r.align4()
	if _, err := r.i32(); err != nil { return err } // sourceMap
	ni, err := r.i32()
	if err != nil { return err }
	if ni < 0 || r.p+ni*8 > len(r.b) { return fmt.Errorf("输入通道数非法 %d", ni) }
	r.p += ni * 8
	if r.p != len(r.b) { return fmt.Errorf("程序条目剩余 %d 字节", len(r.b)-r.p) }
	return nil
}

func validateParamEntry(e []byte) error {
	r := &blobReader{b: e}
	ver, err := r.i32()
	if err != nil { return err }
	if ver != shaderBlobVersion { return fmt.Errorf("版本 %d", ver) }
	nb, err := r.i32()
	if err != nil { return err }
	if nb < 0 || nb > 16 { return fmt.Errorf("CB 数非法 %d", nb) }
	for i := 0; i < nb; i++ {
		if _, err := r.str(); err != nil { return err }
		if _, err := r.i32(); err != nil { return err } // size
		np, err := r.i32()
		if err != nil { return err }
		if np < 0 || np > 4096 { return fmt.Errorf("参数数非法 %d", np) }
		for j := 0; j < np; j++ {
			if _, err := r.str(); err != nil { return err }
			for k := 0; k < 6; k++ {
				if _, err := r.i32(); err != nil { return err }
			}
		}
		ns, err := r.i32()
		if err != nil { return err }
		if ns != 0 { return fmt.Errorf("不支持 struct 参数") }
	}
	nbind, err := r.i32()
	if err != nil { return err }
	if nbind < 0 || nbind > 256 { return fmt.Errorf("绑定数非法 %d", nbind) }
	for i := 0; i < nbind; i++ {
		if _, err := r.str(); err != nil { return err }
		kind, err := r.i32()
		if err != nil { return err }
		if kind < 0 || kind > 4 { return fmt.Errorf("绑定类型非法 %d", kind) }
		extra := 2
		if kind == 0 {
			extra = 3
		}
		for k := 0; k < extra; k++ {
			if _, err := r.i32(); err != nil { return err }
		}
	}
	if r.p != len(r.b) { return fmt.Errorf("参数条目剩余 %d 字节", len(r.b)-r.p) }
	return nil
}

// validateShaderTree 校验解码后的 Shader(48) 树：blob 解压、条目解析、引用完整
func validateShaderTree(v *yVal) error {
	blob := seqToBytes(v.get("compressedBlob"))
	dl := v.get("decompressedLengths")
	if dl == nil || len(dl.Seq) == 0 || len(dl.Seq[0].Seq) == 0 {
		return fmt.Errorf("缺少 decompressedLengths")
	}
	want, _ := strconv.Atoi(dl.Seq[0].Seq[0].Scal)
	raw, err := lz4DecompressBlock(blob, want)
	if err != nil {
		return err
	}
	r := &blobReader{b: raw}
	n, err := r.i32()
	if err != nil { return err }
	if n < 0 || 4+12*n > len(raw) { return fmt.Errorf("目录条目数非法 %d", n) }
	type dirEnt struct{ off, ln, seg int }
	ents := make([]dirEnt, n)
	for i := 0; i < n; i++ {
		o, _ := r.i32(); l, _ := r.i32(); s, _ := r.i32()
		if o < 0 || l < 0 || o+l > len(raw) || s != 0 {
			return fmt.Errorf("条目 %d 范围非法 off=%d len=%d seg=%d", i, o, l, s)
		}
		ents[i] = dirEnt{o, l, s}
	}
	used := map[int]bool{}
	pf := v.get("m_ParsedForm")
	for si, ss := range pf.get("m_SubShaders").Seq {
		for pi, ps := range ss.get("m_Passes").Seq {
			for _, stage := range []string{"progVertex", "progFragment", "progGeometry", "progHull", "progDomain", "progRayTracing"} {
				pr := ps.get(stage)
				if pr == nil {
					continue
				}
				pl := pr.get("m_PlayerSubPrograms")
				pb := pr.get("m_ParameterBlobIndices")
				if pl == nil || pb == nil {
					return fmt.Errorf("%d.%d.%s 缺少 m_PlayerSubPrograms", si, pi, stage)
				}
				if len(pl.Seq) != len(pb.Seq) {
					return fmt.Errorf("%d.%d.%s tier 数不一致", si, pi, stage)
				}
				for ti, grp := range pl.Seq {
					if ti >= len(pb.Seq) || len(grp.Seq) != len(pb.Seq[ti].Seq) {
						return fmt.Errorf("%d.%d.%s tier%d 参数索引数量不一致", si, pi, stage, ti)
					}
					for vi, it := range grp.Seq {
						bid, _ := strconv.Atoi(it.get("m_BlobIndex").Scal)
						pid, _ := strconv.Atoi(pb.Seq[ti].Seq[vi].Scal)
						if bid < 0 || bid >= n || pid < 0 || pid >= n {
							return fmt.Errorf("%d.%d.%s 变体 %d blob 索引越界 %d/%d", si, pi, stage, vi, bid, pid)
						}
						used[bid] = true
						used[pid] = true
						if err := validateProgramEntry(raw[ents[bid].off : ents[bid].off+ents[bid].ln]); err != nil {
							return fmt.Errorf("%d.%d.%s 变体 %d 程序条目无效: %w", si, pi, stage, vi, err)
						}
						if err := validateParamEntry(raw[ents[pid].off : ents[pid].off+ents[pid].ln]); err != nil {
							return fmt.Errorf("%d.%d.%s 变体 %d 参数条目无效: %w", si, pi, stage, vi, err)
						}
					}
				}
			}
		}
	}
	if len(used) == 0 {
		return fmt.Errorf("没有引用任何 blob 条目")
	}
	return nil
}
