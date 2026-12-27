package main

// typetree 驱动的最小读取器：把 SerializedFile 原生类对象的负载按 2022.3.62 的 typetree
// 解成 yVal（与 scene_builtin.go 的 writeTT 对称），用于改写 globalgamemanagers 里的
// 原生对象（如 PlayerSettings）再原样写回。

import (
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"strings"
)

type ttStrPos struct {
	Name  string
	Start int // 字符串内容起止
	Len   int
}

type ttReader struct {
	b    []byte
	p    int
	strs []ttStrPos
}

// ttLocateStrings 按 typetree 走一遍负载，返回所有 string 字段内容的偏移
func ttLocateStrings(classID int32, payload []byte) ([]ttStrPos, int, error) {
	c := loadBuiltinTT()[classID]
	if c == nil {
		return nil, 0, fmt.Errorf("没有类 %d 的 typetree", classID)
	}
	r := &ttReader{b: payload}
	if _, err := ttReadNode(r, c.Root, c.Root.Name); err != nil {
		return nil, r.p, err
	}
	return r.strs, r.p, nil
}

func (r *ttReader) need(n int) error {
	if n < 0 || r.p+n > len(r.b) {
		return fmt.Errorf("越界: 偏移 %d 需要 %d 字节，总长 %d", r.p, n, len(r.b))
	}
	return nil
}
func (r *ttReader) align(n int) {
	for r.p%n != 0 {
		r.p++
	}
}
func (r *ttReader) u32() (uint32, error) {
	if err := r.need(4); err != nil {
		return 0, err
	}
	v := leU32(r.b, r.p)
	r.p += 4
	return v, nil
}

// ttDecodePayload 用内嵌 typetree 把负载解码成 yVal
func ttDecodePayload(classID int32, payload []byte) (*yVal, error) {
	c := loadBuiltinTT()[classID]
	if c == nil {
		return nil, fmt.Errorf("没有类 %d 的 typetree", classID)
	}
	r := &ttReader{b: payload}
	v, err := ttReadNode(r, c.Root, c.Root.Name)
	if err != nil {
		return nil, err
	}
	return v, nil
}

func ttReadNode(r *ttReader, n *ttNode, name string) (*yVal, error) {
	v, err := ttReadNodeInner(r, n, name)
	if err != nil {
		return nil, err
	}
	if n.Meta&0x4000 != 0 {
		r.align(4)
	}
	return v, nil
}

func ttReadNodeInner(r *ttReader, n *ttNode, name string) (*yVal, error) {
	scal := func(s string) *yVal { return &yVal{Scal: s, IsScal: true} }
	switch n.Type {
	case "bool":
		if err := r.need(1); err != nil {
			return nil, err
		}
		b := r.b[r.p]
		r.p++
		if b != 0 {
			return scal("1"), nil
		}
		return scal("0"), nil
	case "SInt8":
		if err := r.need(1); err != nil {
			return nil, err
		}
		x := int8(r.b[r.p])
		r.p++
		return scal(strconv.Itoa(int(x))), nil
	case "UInt8", "char":
		if err := r.need(1); err != nil {
			return nil, err
		}
		x := r.b[r.p]
		r.p++
		return scal(strconv.Itoa(int(x))), nil
	case "short", "SInt16":
		r.align(2)
		if err := r.need(2); err != nil {
			return nil, err
		}
		x := int16(uint16(r.b[r.p]) | uint16(r.b[r.p+1])<<8)
		r.p += 2
		return scal(strconv.Itoa(int(x))), nil
	case "UInt16", "unsigned short":
		r.align(2)
		if err := r.need(2); err != nil {
			return nil, err
		}
		x := uint16(r.b[r.p]) | uint16(r.b[r.p+1])<<8
		r.p += 2
		return scal(strconv.FormatUint(uint64(x), 10)), nil
	case "int", "SInt32", "BitField", "Type*":
		r.align(4)
		u, err := r.u32()
		if err != nil {
			return nil, err
		}
		return scal(strconv.Itoa(int(int32(u)))), nil
	case "unsigned int", "UInt32":
		r.align(4)
		u, err := r.u32()
		if err != nil {
			return nil, err
		}
		return scal(strconv.FormatUint(uint64(u), 10)), nil
	case "long long", "SInt64":
		r.align(4)
		if err := r.need(8); err != nil {
			return nil, err
		}
		x := leI64(r.b, r.p)
		r.p += 8
		return scal(strconv.FormatInt(x, 10)), nil
	case "UInt64", "unsigned long long":
		r.align(4)
		if err := r.need(8); err != nil {
			return nil, err
		}
		x := leI64(r.b, r.p)
		r.p += 8
		return scal(strconv.FormatUint(uint64(x), 10)), nil
	case "float":
		r.align(4)
		u, err := r.u32()
		if err != nil {
			return nil, err
		}
		return scal(strconv.FormatFloat(float64(math.Float32frombits(u)), 'g', -1, 32)), nil
	case "double":
		r.align(4)
		if err := r.need(8); err != nil {
			return nil, err
		}
		x := math.Float64frombits(uint64(leI64(r.b, r.p)))
		r.p += 8
		return scal(strconv.FormatFloat(x, 'g', -1, 64)), nil
	case "string":
		r.align(4)
		l, err := r.u32()
		if err != nil {
			return nil, err
		}
		if err := r.need(int(l)); err != nil {
			return nil, err
		}
		r.strs = append(r.strs, ttStrPos{Name: name, Start: r.p, Len: int(l)})
		s := string(r.b[r.p : r.p+int(l)])
		r.p += int(l)
		for r.p%4 != 0 {
			r.p++
		}
		return scal(s), nil
	case "TypelessData":
		r.align(4)
		l, err := r.u32()
		if err != nil {
			return nil, err
		}
		if err := r.need(int(l)); err != nil {
			return nil, err
		}
		h := hex.EncodeToString(r.b[r.p : r.p+int(l)])
		r.p += int(l)
		for r.p%4 != 0 {
			r.p++
		}
		return scal(h), nil
	case "Hash128", "GUID":
		r.align(4)
		if err := r.need(16); err != nil {
			return nil, err
		}
		h := hex.EncodeToString(r.b[r.p : r.p+16])
		r.p += 16
		return scal(h), nil
	}
	if strings.HasPrefix(n.Type, "PPtr<") {
		r.align(4)
		fid, err := r.u32()
		if err != nil {
			return nil, err
		}
		r.align(4)
		if err := r.need(8); err != nil {
			return nil, err
		}
		pid := leI64(r.b, r.p)
		r.p += 8
		return &yVal{Map: map[string]*yVal{
			"fileID": {Scal: strconv.Itoa(int(int32(fid))), IsScal: true},
			"pathID": {Scal: strconv.FormatInt(pid, 10), IsScal: true},
		}}, nil
	}
	if n.Type == "vector" || n.Type == "staticvector" || n.Type == "set" || n.Type == "Array" || n.Type == "map" {
		var dataNode *ttNode
		for _, k := range n.Kids {
			if k.Name == "Array" || k.Type == "Array" {
				for _, kk := range k.Kids {
					if kk.Name == "data" {
						dataNode = kk
					}
				}
			}
			if k.Name == "data" && dataNode == nil {
				dataNode = k
			}
		}
		if dataNode == nil {
			return nil, fmt.Errorf("typetree %s(%s) 缺少 data 节点", n.Name, n.Type)
		}
		r.align(4)
		cnt, err := r.u32()
		if err != nil {
			return nil, err
		}
		if cnt > 100_000_000 {
			return nil, fmt.Errorf("vector %s 数量异常 %d", n.Name, cnt)
		}
		out := &yVal{Seq: make([]*yVal, 0, 0)}
		for i := uint32(0); i < cnt; i++ {
			e, err := ttReadNode(r, dataNode, n.Name)
			if err != nil {
				return nil, fmt.Errorf("%s[%d]: %w", n.Name, i, err)
			}
			out.Seq = append(out.Seq, e)
		}
		return out, nil
	}
	if len(n.Kids) == 0 {
		if n.Size > 0 {
			if err := r.need(n.Size); err != nil {
				return nil, err
			}
			h := hex.EncodeToString(r.b[r.p : r.p+n.Size])
			r.p += n.Size
			return &yVal{Scal: h, IsScal: true}, nil
		}
		return nil, fmt.Errorf("未知叶子节点 %s: %s", n.Name, n.Type)
	}
	m := map[string]*yVal{}
	for _, k := range n.Kids {
		kv, err := ttReadNode(r, k, k.Name)
		if err != nil {
			return nil, fmt.Errorf("%s.%s: %w", n.Name, k.Name, err)
		}
		m[k.Name] = kv
	}
	return &yVal{Map: m}, nil
}