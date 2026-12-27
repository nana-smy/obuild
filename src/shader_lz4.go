// shader_lz4.go — 纯 Go 的 LZ4 block 压缩器（无帧头/无长度前缀，与 Unity compressedBlob 一致）。
// 贪心哈希匹配，输出标准 LZ4 block 序列，可由 lz4.block.decompress 解出。
package main

import "encoding/binary"

func lz4CompressBlock(src []byte) []byte {
	n := len(src)
	if n == 0 {
		return []byte{0}
	}
	// LZ4 末尾 5 字节必须是字面量，最后一个匹配起点不超过 n-12
	limit := n - 12
	const hashBits = 16
	table := make([]int32, 1<<hashBits)
	for i := range table {
		table[i] = -1
	}
	hash := func(p int) int {
		v := binary.LittleEndian.Uint32(src[p:])
		return int((v * 2654435761) >> (32 - hashBits))
	}
	out := make([]byte, 0, n+16)
	emit := func(lit []byte, off, matchLen int) {
		litLen := len(lit)
		tok := byte(0)
		if litLen >= 15 {
			tok = 0xF0
		} else {
			tok = byte(litLen << 4)
		}
		if matchLen > 0 {
			ml := matchLen - 4
			if ml >= 15 {
				tok |= 0x0F
			} else {
				tok |= byte(ml)
			}
		}
		out = append(out, tok)
		if litLen >= 15 {
			rem := litLen - 15
			for rem >= 255 {
				out = append(out, 255)
				rem -= 255
			}
			out = append(out, byte(rem))
		}
		out = append(out, lit...)
		if matchLen > 0 {
			var ob [2]byte
			binary.LittleEndian.PutUint16(ob[:], uint16(off))
			out = append(out, ob[0], ob[1])
			ml := matchLen - 4
			if ml >= 15 {
				rem := ml - 15
				for rem >= 255 {
					out = append(out, 255)
					rem -= 255
				}
				out = append(out, byte(rem))
			}
		}
	}
	anchor := 0
	pos := 0
	for pos < limit {
		h := hash(pos)
		ref := int(table[h])
		table[h] = int32(pos)
		if ref >= 0 && pos-ref <= 65535 && pos-ref > 0 &&
			src[ref] == src[pos] && src[ref+1] == src[pos+1] && src[ref+2] == src[pos+2] && src[ref+3] == src[pos+3] {
			// 扩展匹配，最多扩展到 n-5
			ml := 4
			for pos+ml < n-5 && src[ref+ml] == src[pos+ml] {
				ml++
			}
			emit(src[anchor:pos], pos-ref, ml)
			// 把匹配区域内的位置也记进哈希，提升后续压缩率
			for i := pos + 1; i < pos+ml && i < limit; i++ {
				table[hash(i)] = int32(i)
			}
			pos += ml
			anchor = pos
			continue
		}
		pos++
	}
	emit(src[anchor:], 0, 0)
	return out
}
