package main

// MonoBehaviour 字段的通用序列化：按编译产物（Assembly-CSharp/插件/引擎模块）里的托管类型信息，
// 把场景 YAML 的嵌套结构写成 Unity 的二进制布局。
// 对齐规则沿用已验证的 typetree 规则：4 字节类型（int/uint/float/PPtr/枚举/string 头/long/double）先对齐 4，
// short/ushort 对齐 2，bool/byte/sbyte/char 1 字节不对齐。

import (
	"fmt"
	"os"
	"math"
	"strconv"
	"strings"
)

// extRefUnresolved 统计跨资产 PPtr（带 guid 的外部引用）：暂写空引用
var extRefUnresolved int
var extRefSamples []string

var mbTracePat = os.Getenv("OBUILD_MBTRACE")
var mbTraceCur string

func (nb *nativeBuilder) writeManagedFields(b *binBuf, tl *typeLayout, m *yVal, depth int) error {
	tracing := depth == 0 && mbTracePat != "" && strings.Contains(mbTraceCur, mbTracePat)
	if tracing {
		fmt.Fprintf(os.Stderr, "MBTRACE class=%s start=%d\n", mbTraceCur, b.Len())
	}
	for _, f := range tl.Fields {
		if tracing {
			fmt.Fprintf(os.Stderr, "  f=%s t=%s off=%d\n", f.Name, f.Type, b.Len())
		}
		var v *yVal
		if m != nil {
			v = m.get(f.Name)
		}
		if err := nb.writeManagedValue(b, f.Type, v, depth); err != nil {
			return fmt.Errorf("字段 %s(%s): %w", f.Name, f.Type, err)
		}
	}
	if tracing {
		fmt.Fprintf(os.Stderr, "  END off=%d\n", b.Len())
	}
	return nil
}

func mScalar(v *yVal) (string, bool) {
	if v == nil || !v.IsScal {
		return "", false
	}
	return strings.TrimSpace(v.Scal), true
}

func mFloat(v *yVal) float64 {
	s, ok := mScalar(v)
	if !ok {
		return 0
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return f
}

func mNumField(v *yVal, k string, def float64) float64 {
	if v == nil || v.Map == nil {
		return def
	}
	x := v.Map[k]
	if x == nil {
		return def
	}
	if x.IsScal {
		f, err := strconv.ParseFloat(strings.TrimSpace(x.Scal), 64)
		if err == nil {
			return f
		}
		return def
	}
	return def
}

func (nb *nativeBuilder) writeManagedValue(b *binBuf, typ string, v *yVal, depth int) error {
	if depth > 24 {
		return fmt.Errorf("嵌套过深")
	}
	switch typ {
	case "bool":
		// Unity 托管字段的 bool 占 4 字节槽位（首字节 0/1，后 3 字节补零），原始 level0 与引擎实测双重验证
		ttAlign4(b)
		if yBool(v) {
			b.u32(1)
		} else {
			b.u32(0)
		}
		return nil
	case "char":
		// 托管 char 是 UTF-16 码元：2 字节、2 字节对齐
		ttAlign(b, 2)
		s, _ := mScalar(v)
		n, _ := strconv.ParseInt(s, 10, 64)
		b.u16(uint16(n))
		return nil
	case "sbyte", "byte":
		// Unity 托管字段的 byte/sbyte 也占 4 字节对齐槽（引擎实测：TMP_FontAsset.italicStyle/tabSize 各占 4 字节）
		ttAlign4(b)
		s, _ := mScalar(v)
		n, _ := strconv.ParseInt(s, 10, 64)
		if typ == "byte" {
			b.i32(int32(uint8(n)))
		} else {
			b.i32(int32(int8(n)))
		}
		return nil
	case "short", "ushort":
		ttAlign(b, 2)
		s, _ := mScalar(v)
		n, _ := strconv.ParseInt(s, 10, 64)
		b.i16(int16(n))
		return nil
	case "int", "uint":
		ttAlign4(b)
		s, _ := mScalar(v)
		n, _ := strconv.ParseInt(s, 10, 64)
		b.i32(int32(n))
		return nil
	case "long", "ulong":
		ttAlign4(b)
		s, _ := mScalar(v)
		n, _ := strconv.ParseInt(s, 10, 64)
		if n == 0 && s != "" && s != "0" {
			if u, e2 := strconv.ParseUint(s, 10, 64); e2 == nil {
				n = int64(u)
			}
		}
		b.i64(n)
		return nil
	case "float":
		ttAlign4(b)
		b.u32(math.Float32bits(float32(mFloat(v))))
		return nil
	case "double":
		ttAlign4(b)
		b.u64(math.Float64bits(mFloat(v)))
		return nil
	case "string":
		ttAlign4(b)
		s, ok := mScalar(v)
		if !ok {
			s = ""
		}
		b.str(s)
		return nil
	case "UnityEngine.Vector2":
		ttAlign4(b)
		b.f32(float32(mNumField(v, "x", 0)))
		b.f32(float32(mNumField(v, "y", 0)))
		return nil
	case "UnityEngine.Vector3":
		ttAlign4(b)
		b.f32(float32(mNumField(v, "x", 0)))
		b.f32(float32(mNumField(v, "y", 0)))
		b.f32(float32(mNumField(v, "z", 0)))
		return nil
	case "UnityEngine.Vector4":
		ttAlign4(b)
		b.f32(float32(mNumField(v, "x", 0)))
		b.f32(float32(mNumField(v, "y", 0)))
		b.f32(float32(mNumField(v, "z", 0)))
		b.f32(float32(mNumField(v, "w", 0)))
		return nil
	case "UnityEngine.Quaternion":
		ttAlign4(b)
		b.f32(float32(mNumField(v, "x", 0)))
		b.f32(float32(mNumField(v, "y", 0)))
		b.f32(float32(mNumField(v, "z", 0)))
		b.f32(float32(mNumField(v, "w", 1)))
		return nil
	case "UnityEngine.Color":
		ttAlign4(b)
		b.f32(float32(mNumField(v, "r", 0)))
		b.f32(float32(mNumField(v, "g", 0)))
		b.f32(float32(mNumField(v, "b", 0)))
		b.f32(float32(mNumField(v, "a", 1)))
		return nil
	case "UnityEngine.Color32":
		b.u8(byte(mNumField(v, "r", 0)))
		b.u8(byte(mNumField(v, "g", 0)))
		b.u8(byte(mNumField(v, "b", 0)))
		b.u8(byte(mNumField(v, "a", 255)))
		return nil
	case "UnityEngine.Vector2Int":
		ttAlign4(b)
		b.i32(int32(mNumField(v, "x", mNumField(v, "m_X", 0))))
		b.i32(int32(mNumField(v, "y", mNumField(v, "m_Y", 0))))
		return nil
	case "UnityEngine.Vector3Int":
		ttAlign4(b)
		b.i32(int32(mNumField(v, "x", mNumField(v, "m_X", 0))))
		b.i32(int32(mNumField(v, "y", mNumField(v, "m_Y", 0))))
		b.i32(int32(mNumField(v, "z", mNumField(v, "m_Z", 0))))
		return nil
	case "UnityEngine.LayerMask":
		ttAlign4(b)
		b.i32(int32(mNumField(v, "m_Bits", mNumField(v, "m_Mask", 0))))
		return nil
	case "UnityEngine.Bounds":
		ttAlign4(b)
		if c := v.Map["m_Center"]; c != nil {
			b.f32(float32(mNumField(c, "x", 0))); b.f32(float32(mNumField(c, "y", 0))); b.f32(float32(mNumField(c, "z", 0)))
		} else { b.u32(0); b.u32(0); b.u32(0) }
		if c := v.Map["m_Extents"]; c != nil {
			b.f32(float32(mNumField(c, "x", 0))); b.f32(float32(mNumField(c, "y", 0))); b.f32(float32(mNumField(c, "z", 0)))
		} else { b.u32(0); b.u32(0); b.u32(0) }
		return nil
	case "UnityEngine.Rect":
		ttAlign4(b)
		b.f32(float32(mNumField(v, "x", 0)))
		b.f32(float32(mNumField(v, "y", 0)))
		b.f32(float32(mNumField(v, "width", 0)))
		b.f32(float32(mNumField(v, "height", 0)))
		return nil
	case "UnityEngine.AnimationCurve":
		// 原生 AnimationCurve：count(i32) + 每帧 {time,value,inSlope,outSlope(f32),weightedMode(i32),inWeight,outWeight(f32)} + pre/post/rotationOrder(i32)
		ttAlign4(b)
		var keys []*yVal
		if v != nil && v.Map != nil {
			if c := v.Map["m_Curve"]; c != nil {
				keys = c.Seq
			}
		}
		b.i32(int32(len(keys)))
		// 2022.3 UnityPy typetree 实测（AudioSource 回放曲线）：Keyframe 仍是 7 字段 28 字节：
		// time,value,inSlope,outSlope,weightedMode(int),inWeight,outWeight
		for _, k := range keys {
			b.f32(float32(mNumField(k, "time", 0)))
			b.f32(float32(mNumField(k, "value", 0)))
			b.f32(float32(mNumField(k, "inSlope", 0)))
			b.f32(float32(mNumField(k, "outSlope", 0)))
			b.i32(int32(mNumField(k, "weightedMode", mNumField(k, "tangentMode", 0))))
			b.f32(float32(mNumField(k, "inWeight", 0)))
			b.f32(float32(mNumField(k, "outWeight", 0)))
		}
		b.i32(int32(mNumField(v, "m_PreInfinity", 2)))
		b.i32(int32(mNumField(v, "m_PostInfinity", 2)))
		b.i32(int32(mNumField(v, "m_RotationOrder", 4)))
		return nil
	case "UnityEngine.Gradient":
		// 原生 Gradient（typetree sz=164）：key0..7(ColorRGBA 16B) + ctime0..7(u16) + atime0..7(u16) + m_Mode/m_ColorSpace/m_NumColorKeys/m_NumAlphaKeys(u8×4)
		ttAlign4(b)
		for i := 0; i < 8; i++ {
			var kv *yVal
			if v != nil && v.Map != nil {
				kv = v.Map[fmt.Sprintf("key%d", i)]
			}
			b.f32(float32(mNumField(kv, "r", 0)))
			b.f32(float32(mNumField(kv, "g", 0)))
			b.f32(float32(mNumField(kv, "b", 0)))
			b.f32(float32(mNumField(kv, "a", 0)))
		}
		for i := 0; i < 8; i++ {
			b.u16(uint16(int32(mNumField(v, fmt.Sprintf("ctime%d", i), 0))))
		}
		for i := 0; i < 8; i++ {
			b.u16(uint16(int32(mNumField(v, fmt.Sprintf("atime%d", i), 0))))
		}
		// 2022.3 原生 Gradient 实测为 164 字节：尾部 4 个 u8（m_Mode, m_ColorSpace, m_NumColorKeys, m_NumAlphaKeys）
		b.u8(byte(int32(mNumField(v, "m_Mode", 0))))
		b.u8(byte(int32(mNumField(v, "m_ColorSpace", 0))))
		b.u8(byte(int32(mNumField(v, "m_NumColorKeys", 2))))
		b.u8(byte(int32(mNumField(v, "m_NumAlphaKeys", 2))))
		return nil
	case "UnityEngine.GUIStyle":
		return fmt.Errorf("原生结构体 %s 暂未支持", typ)
	}
	// 数组 / List<T>
	if strings.HasSuffix(typ, "[]") {
		return nb.writeManagedArray(b, typ[:len(typ)-2], v, depth)
	}
	const listPrefix = "System.Collections.Generic.List`1<"
	if strings.HasPrefix(typ, listPrefix) && strings.HasSuffix(typ, ">") {
		return nb.writeManagedArray(b, typ[len(listPrefix):len(typ)-1], v, depth)
	}
	tl := nb.layouts.Types[typ]
	if tl == nil {
		return fmt.Errorf("类型 %s 不在布局表里", typ)
	}
	switch tl.Kind {
	case "enum":
		ttAlign4(b)
		s, _ := mScalar(v)
		n, _ := strconv.ParseInt(s, 10, 64)
		b.i32(int32(n))
		return nil
	case "struct":
		return nb.writeManagedFields(b, tl, v, depth+1)
	case "class":
		if tl.Obj {
			// PPtr
			ttAlign4(b)
			fid, pid := int32(0), int64(0)
			if v != nil && v.Map != nil {
				g := ""
				if gv := v.Map["guid"]; gv != nil && gv.IsScal {
					g = strings.TrimSpace(gv.Scal)
				}
				if len(g) == 32 {
					if gRefHook != nil {
						fid, pid = gRefHook(g, yamlRefIDVal(v))
					} else {
						extRefUnresolved++
						if len(extRefSamples) < 12 {
							extRefSamples = append(extRefSamples, typ+" fileID="+v.Map["fileID"].str()+" guid="+g)
						}
					}
				} else {
					pid = yamlRefIDVal(v)
					if gLocalHook != nil {
						pid = gLocalHook(pid)
					}
				}
			}
			b.i32(fid)
			b.i64(pid)
			return nil
		}
		// [Serializable] 非 Object 类：内联；对齐基准切到类起点，写完恢复并做尾部 4 字节对齐
		oldBase := b.abase
		b.abase = b.Len()
		err := nb.writeManagedFields(b, tl, v, depth+1)
		b.abase = oldBase
		if err != nil {
			return err
		}
		ttAlign4(b)
		return nil
	}
	return fmt.Errorf("未知类型类别 %s", tl.Kind)
}

func (nb *nativeBuilder) writeManagedArray(b *binBuf, elem string, v *yVal, depth int) error {
	var elems []*yVal
	if v != nil && v.Seq != nil {
		elems = v.Seq
	}
	ttAlign4(b)
	b.i32(int32(len(elems)))
	// Unity 的 vector 元素为结构体/标量时按元素类型逐个写；若元素类型含 4 字节成员会在每元素前对齐
	for _, e := range elems {
		if err := nb.writeManagedValue(b, elem, e, depth+1); err != nil {
			return fmt.Errorf("数组元素(%s): %w", elem, err)
		}
	}
	return nil
}

func yamlRefIDVal(v *yVal) int64 {
	if v == nil || v.Map == nil {
		return 0
	}
	f := v.Map["fileID"]
	if f == nil || !f.IsScal {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(f.Scal), 10, 64)
	if err != nil {
		return 0
	}
	return n
}