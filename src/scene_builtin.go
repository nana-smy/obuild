package main

// 内建组件通用序列化器：用 2022.3.62 发布版 typetree（来自 AssetRipper/TypeTreeDumps 的
// StructsData/release/2022.3.62f3.dat，仅嵌入需要的类）把场景 YAML 的嵌套结构写进 SerializedFile。
// 与 scene_native.go 的手写 GameObject/Transform/MonoBehaviour 互补：这里是数据驱动的通用路径。

import (
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
)

//go:embed typetree_data.json
var builtinTypeTreeJSON []byte

type ttNode struct {
	Level int
	Type  string
	Name  string
	Size  int
	Meta  uint32
	Kids  []*ttNode
}

type ttClass struct {
	Name string
	Root *ttNode
	flat []*ttNode
}

var (
	ttMu    sync.Mutex
	ttCache map[int32]*ttClass
)

func loadBuiltinTT() map[int32]*ttClass {
	if ttCache != nil {
		return ttCache
	}
	ttMu.Lock()
	defer ttMu.Unlock()
	if ttCache != nil {
		return ttCache
	}
	var raw map[string]struct {
		Name  string            `json:"name"`
		Nodes [][]json.RawMessage `json:"nodes"`
	}
	if err := json.Unmarshal(builtinTypeTreeJSON, &raw); err != nil {
		panic("typetree_data.json: " + err.Error())
	}
	out := map[int32]*ttClass{}
	for k, v := range raw {
		cid, _ := strconv.Atoi(k)
		var flat []*ttNode
		for _, arr := range v.Nodes {
			var lvl int
			var typ, name string
			var size int
			var meta uint32
			_ = json.Unmarshal(arr[0], &lvl)
			_ = json.Unmarshal(arr[1], &typ)
			_ = json.Unmarshal(arr[2], &name)
			_ = json.Unmarshal(arr[3], &size)
			_ = json.Unmarshal(arr[4], &meta)
			flat = append(flat, &ttNode{Level: lvl, Type: typ, Name: name, Size: size, Meta: meta})
		}
		// 按 level 还原树
		var root *ttNode
		stack := []*ttNode{}
		for _, n := range flat {
			for len(stack) > 0 && stack[len(stack)-1].Level >= n.Level {
				stack = stack[:len(stack)-1]
			}
			if len(stack) == 0 {
				if root == nil {
					root = n
				}
			} else {
				p := stack[len(stack)-1]
				p.Kids = append(p.Kids, n)
			}
			stack = append(stack, n)
		}
		out[int32(cid)] = &ttClass{Name: v.Name, Root: root, flat: flat}
	}
	ttCache = out
	return out
}

// ---------------------------------------------------------------- 场景 YAML 的嵌套结构

type yVal struct {
	Scal string
	IsScal bool
	Seq  []*yVal
	Map  map[string]*yVal
	Raw  []byte // 大块原始字节（如 Font.m_FontData），写 vector<char> 时直接落盘
}

func (v *yVal) get(k string) *yVal {
	if v == nil || v.Map == nil {
		return nil
	}
	return v.Map[k]
}

func (v *yVal) str() string {
	if v == nil {
		return ""
	}
	return v.Scal
}

// parseYAMLTree：把一段场景 YAML（某文档去掉首行后的各行）解析成嵌套结构。
// 只支持 Unity 场景/预制体用到的语法子集：缩进 map、"- " 序列、flow map/list、标量。
func parseYAMLTree(lines []string) *yVal {
	i := 0
	return parseYBlock(lines, &i, 0)
}

func yIndent(s string) int {
	n := 0
	for n < len(s) && s[n] == ' ' {
		n++
	}
	return n
}

func parseYBlock(lines []string, i *int, minIndent int) *yVal {
	// 跳过空行
	for *i < len(lines) && strings.TrimSpace(lines[*i]) == "" {
		*i++
	}
	if *i >= len(lines) {
		return &yVal{Map: map[string]*yVal{}}
	}
	ind := yIndent(lines[*i])
	if ind < minIndent {
		return &yVal{Map: map[string]*yVal{}}
	}
	if strings.HasPrefix(strings.TrimSpace(lines[*i]), "- ") || strings.TrimSpace(lines[*i]) == "-" {
		return parseYSeq(lines, i, ind)
	}
	return parseYMap(lines, i, ind)
}

func parseYSeq(lines []string, i *int, ind int) *yVal {
	seq := &yVal{Seq: []*yVal{}}
	for *i < len(lines) {
		ln := lines[*i]
		if strings.TrimSpace(ln) == "" {
			*i++
			continue
		}
		cur := yIndent(ln)
		if cur < ind || !(strings.HasPrefix(strings.TrimSpace(ln), "- ") || strings.TrimSpace(ln) == "-") {
			break
		}
		if cur > ind {
			break
		}
		body := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(ln), "-"))
		// 该序列项后面可能跟同项续行（缩进 > ind）
		start := *i + 1
		end := start
		for end < len(lines) {
			t := strings.TrimSpace(lines[end])
			if t == "" {
				end++
				continue
			}
			if yIndent(lines[end]) <= ind {
				break
			}
			end++
		}
		itemLines := append([]string{}, lines[start:end]...)
		*i = end
		if body == "" {
			// "- \n  <block>"
			j := 0
			seq.Seq = append(seq.Seq, parseYBlock(itemLines, &j, 0))
			continue
		}
		if k := ySplitKey(body); k >= 0 {
			// 映射项：首行 "key: value"，续行是其兄弟键
			synth := append([]string{strings.Repeat(" ", ind+2) + body}, itemLines...)
			j := 0
			first := parseYMap(synth, &j, ind+2)
			// 续行可能继续同一个 map（parseYMap 会按缩进吃掉）
			seq.Seq = append(seq.Seq, first)
			continue
		}
		seq.Seq = append(seq.Seq, yScalarVal(body))
	}
	return seq
}

func parseYMap(lines []string, i *int, ind int) *yVal {
	m := &yVal{Map: map[string]*yVal{}}
	for *i < len(lines) {
		ln := lines[*i]
		if strings.TrimSpace(ln) == "" {
			*i++
			continue
		}
		cur := yIndent(ln)
		if cur < ind {
			break
		}
		if cur > ind {
			// 异常缩进：跳过
			*i++
			continue
		}
		trim := strings.TrimSpace(ln)
		if strings.HasPrefix(trim, "- ") || trim == "-" {
			break
		}
		k, v, ok := ySplitKV(trim)
		if !ok {
			*i++
			continue
		}
		*i++
		if v != "" {
			if q, content, open := yQuoteStart(v); open {
				// 多行引号标量：后续行直到出现未转义的闭引号
				buf := content
				for {
					if *i >= len(lines) {
						break
					}
					ln2 := strings.TrimRight(lines[*i], "\r")
					*i++
					buf += "\n" + ln2
					if _, closed := scanYQuote(buf, q); closed {
						break
					}
				}
				if idx, closed := scanYQuote(buf, q); closed {
					buf = buf[:idx]
				}
				m.Map[k] = &yVal{Scal: yFoldQuoted(buf, q), IsScal: true}
				continue
			}
			m.Map[k] = yScalarVal(v)
			continue
		}
		// 块：看下一行的缩进
		j := *i
		for j < len(lines) && strings.TrimSpace(lines[j]) == "" {
			j++
		}
		if j < len(lines) && yIndent(lines[j]) > cur {
			*i = j
			child := parseYBlock(lines, i, cur+1)
			m.Map[k] = child
		} else if j < len(lines) && yIndent(lines[j]) == cur && (strings.HasPrefix(strings.TrimSpace(lines[j]), "- ") || strings.TrimSpace(lines[j]) == "-") {
			// Unity 的序列常与键同缩进（"m_Children:\n- {fileID: 0}"）
			*i = j
			m.Map[k] = parseYSeq(lines, i, cur)
		} else {
			m.Map[k] = &yVal{Map: map[string]*yVal{}}
		}
	}
	return m
}

// ySplitKV: "key: value" / "key:"（value 可含 ':'，只在第一个 ': ' 或末尾 ':' 切）
func ySplitKV(s string) (key, val string, ok bool) {
	if i := strings.Index(s, ": "); i >= 0 {
		return strings.TrimSpace(s[:i]), strings.TrimSpace(s[i+2:]), true
	}
	if strings.HasSuffix(s, ":") {
		return strings.TrimSpace(strings.TrimSuffix(s, ":")), "", true
	}
	return "", "", false
}

func ySplitKey(s string) int {
	// 判断是否 "key: ..." 形式
	if i := strings.Index(s, ": "); i >= 0 && !strings.ContainsAny(s[:i], "[]{}") {
		return i
	}
	if strings.HasSuffix(s, ":") {
		return len(s) - 1
	}
	return -1
}

func yScalarVal(s string) *yVal {
	s = strings.TrimSpace(s)
	if s == "" || s == "~" || s == "null" {
		return nil
	}
	if strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") {
		inner := strings.TrimSpace(s[1 : len(s)-1])
		m := &yVal{Map: map[string]*yVal{}}
		if inner == "" {
			return m
		}
		for _, part := range ySplitFlow(inner) {
			k, v, ok := ySplitKV(part)
			if ok {
				m.Map[k] = yScalarVal(v)
			}
		}
		return m
	}
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		inner := strings.TrimSpace(s[1 : len(s)-1])
		q := &yVal{Seq: []*yVal{}}
		if inner == "" {
			return q
		}
		for _, part := range ySplitFlow(inner) {
			q.Seq = append(q.Seq, yScalarVal(part))
		}
		return q
	}
	if len(s) >= 2 && ((s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"')) {
		return &yVal{Scal: s[1 : len(s)-1], IsScal: true}
	}
	return &yVal{Scal: s, IsScal: true}
}

// ySplitFlow: 在顶层逗号处切（忽略花括号/方括号/引号内部）
func ySplitFlow(s string) []string {
	var out []string
	depth := 0
	inq := byte(0)
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inq != 0 {
			if c == inq {
				inq = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			inq = c
		case '{', '[':
			depth++
		case '}', ']':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	out = append(out, strings.TrimSpace(s[start:]))
	return out
}

// ---------------------------------------------------------------- typetree → 二进制写入

func ttAlign4(b *binBuf) { for (b.Len()-b.abase)%4 != 0 { b.WriteByte(0) } }
func ttAlign(b *binBuf, n int) { for (b.Len()-b.abase)%n != 0 { b.WriteByte(0) } }
func ttAlign8(b *binBuf) { ttAlign(b, 8) }

func yFloat(v *yVal, def float64) float64 {
	if v == nil || !v.IsScal {
		return def
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(v.Scal), 64)
	if err != nil {
		return def
	}
	return f
}

func yInt(v *yVal, def int64) int64 {
	if v == nil || !v.IsScal {
		return def
	}
	s := strings.TrimSpace(v.Scal)
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n
	}
	if u, err := strconv.ParseUint(s, 10, 64); err == nil {
		return int64(u)
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return int64(f)
	}
	return def
}

func yBool(v *yVal) bool {
	if v == nil || !v.IsScal {
		return false
	}
	s := strings.TrimSpace(v.Scal)
	return s == "1" || strings.EqualFold(s, "true") || strings.EqualFold(s, "yes")
}

// writeTT：按 typetree 节点写一个值（v 可为 nil → 写默认值）。
// typetree 的 meta 标志 0x4000 = 该节点写完后把流对齐到 4 字节（Unity 引擎按此对齐）。
func writeTT(b *binBuf, n *ttNode, v *yVal) error {
	if err := writeTTInner(b, n, v); err != nil {
		return err
	}
	if n.Meta&0x4000 != 0 {
		ttAlign4(b)
	}
	return nil
}

func writeTTInner(b *binBuf, n *ttNode, v *yVal) error {
	switch n.Type {
	case "bool":
		if yBool(v) {
			b.u8(1)
		} else {
			b.u8(0)
		}
		return nil
	case "SInt8", "UInt8", "char":
		b.u8(byte(yInt(v, 0)))
		return nil
	case "short", "SInt16":
		ttAlign(b, 2)
		b.i16(int16(yInt(v, 0)))
		return nil
	case "UInt16", "unsigned short":
		ttAlign(b, 2)
		b.u16(uint16(yInt(v, 0)))
		return nil
	case "int", "SInt32", "BitField", "Type*":
		ttAlign4(b)
		b.i32(int32(yInt(v, 0)))
		return nil
	case "unsigned int", "UInt32":
		ttAlign4(b)
		b.u32(uint32(yInt(v, 0)))
		return nil
	case "long long", "SInt64":
		ttAlign4(b)
		b.i64(yInt(v, 0))
		return nil
	case "UInt64", "unsigned long long", "FileSize":
		ttAlign4(b)
		b.i64(yInt(v, 0))
		return nil
	case "float":
		ttAlign4(b)
		b.u32(math.Float32bits(float32(yFloat(v, 0))))
		return nil
	case "double":
		ttAlign4(b)
		b.u64(math.Float64bits(yFloat(v, 0)))
		return nil
	case "string":
		ttAlign4(b)
		s := ""
		if v != nil && v.IsScal {
			s = v.Scal
		}
		b.str(s)
		return nil
	case "TypelessData":
		ttAlign4(b)
		if v != nil && v.IsScal {
			if raw, err := hex.DecodeString(strings.ReplaceAll(v.Scal, " ", "")); err == nil {
				b.u32(uint32(len(raw)))
				b.Write(raw)
				ttAlign4(b)
				return nil
			}
		}
		b.u32(0)
		return nil
	case "Hash128", "GUID":
		ttAlign4(b)
		var raw []byte
		if v != nil && v.IsScal {
			h := strings.ReplaceAll(strings.ReplaceAll(v.Scal, "-", ""), " ", "")
			if len(h) == 32 {
				raw, _ = hex.DecodeString(h)
			}
		}
		for len(raw) < 16 {
			raw = append(raw, 0)
		}
		b.Write(raw[:16])
		return nil
	}
	if strings.HasPrefix(n.Type, "PPtr<") {
		ttAlign4(b)
		fileID, pathID := int64(0), int64(0)
		if v != nil && v.Map != nil {
			g := ""
			if gv := v.Map["guid"]; gv != nil && gv.IsScal {
				g = strings.TrimSpace(gv.Scal)
			}
			if len(g) == 32 {
				if gRefHook != nil {
					// 外部资源引用（带 guid）→ 交给钩子解析（场景：资产包 fileID；资产包：本文件/内建）
					fid, pid := gRefHook(g, yInt(v.Map["fileID"], 0))
					b.i32(fid)
					b.i64(pid)
					return nil
				}
				// 无钩子：保持 fileID / pathID 原值
				fileID = yInt(v.Map["fileID"], 0)
				pathID = yInt(v.Map["pathID"], 0)
			} else {
				// 本地对象引用：Unity YAML 写成 {fileID: <本文件 pathID>}；二进制 PPtr 需 fileID=0 + pathID
				pathID = yInt(v.Map["fileID"], 0)
				if p := yInt(v.Map["pathID"], 0); p != 0 {
					pathID = p
				}
				if gLocalHook != nil {
					pathID = gLocalHook(pathID)
				}
			}
		}
		b.i32(int32(fileID))
		ttAlign4(b)
		b.i64(pathID)
		return nil
	}
	// vector / staticvector / set / Array：size + data
	if n.Type == "vector" || n.Type == "staticvector" || n.Type == "set" || n.Type == "Array" || n.Type == "map" {
		var arr, dataNode *ttNode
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
			if k.Name == "size" && arr == nil {
				arr = k
			}
		}
		_ = arr
		var elems []*yVal
		if v != nil && v.Seq != nil {
			elems = v.Seq
		}
		ttAlign4(b)
		if v != nil && v.Raw != nil {
			b.i32(int32(len(v.Raw)))
			if dataNode == nil {
				return fmt.Errorf("typetree %s(%s) 缺少 data 节点", n.Name, n.Type)
			}
			b.Write(v.Raw)
			return nil
		}
		b.i32(int32(len(elems)))
		if dataNode == nil {
			return fmt.Errorf("typetree %s(%s) 缺少 data 节点", n.Name, n.Type)
		}
		isMap := n.Type == "map"
		for _, e := range elems {
			// ttDecodePayload 解出的 map/pair 是 {"first":..., "second":...}，与 YAML 单键映射不同，直接按 pair 两字段写
			if isMap && dataNode.Type == "pair" && len(dataNode.Kids) >= 2 && e != nil && e.Map != nil && e.Map["first"] != nil && e.Map["second"] != nil && dataNode.Kids[0].Name == "first" {
				if err := writeTT(b, dataNode.Kids[0], e.Map["first"]); err != nil {
					return err
				}
				if err := writeTT(b, dataNode.Kids[1], e.Map["second"]); err != nil {
					return err
				}
				continue
			}
			if isMap && dataNode.Type == "pair" && len(dataNode.Kids) >= 2 && e != nil && e.Map != nil {
				// Unity 的 map 在 YAML 里写成单键映射序列：- key: value
				key, val := "", (*yVal)(nil)
				if e.Map != nil {
					for kk, vv := range e.Map {
						key, val = kk, vv
						break
					}
				}
				if err := writeTT(b, dataNode.Kids[0], &yVal{Scal: key, IsScal: true}); err != nil {
					return err
				}
				if err := writeTT(b, dataNode.Kids[1], val); err != nil {
					return err
				}
				continue
			}
			if err := writeTT(b, dataNode, e); err != nil {
				return err
			}
		}
		return nil
	}
	if n.Type == "pair" && len(n.Kids) >= 2 && n.Kids[0].Type == "GUID" && v != nil && v.Map != nil && len(v.Map) == 1 {
		// Sprite.m_RenderDataKey 这类 pair<GUID,SInt64> 在 YAML 里写成 "<32hex>: <id>"
		for kk, vv := range v.Map {
			if err := writeTT(b, n.Kids[0], &yVal{Scal: kk, IsScal: true}); err != nil {
				return err
			}
			return writeTT(b, n.Kids[1], vv)
		}
	}
	// 结构体：按子节点顺序写
	if len(n.Kids) == 0 {
		// 未知的定长叶子：按 byteSize 写零
		if n.Size > 0 {
			for i := 0; i < n.Size; i++ {
				b.u8(0)
			}
			return nil
		}
		return fmt.Errorf("无法序列化叶子节点 %s: %s", n.Name, n.Type)
	}
	for _, k := range n.Kids {
		var kv *yVal
		if v != nil && v.Map != nil {
			kv = v.Map[k.Name]
			// Unity 文本 YAML 的 TypelessData：字段名写字节数，实际 16 进制在兄弟键 _typelessdata
			if k.Type == "TypelessData" {
				if td := v.Map["_typelessdata"]; td != nil && td.IsScal && len(strings.TrimSpace(td.Scal)) > 0 && len(strings.TrimSpace(td.Scal))%2 == 0 {
					kv = td
				} else if kv != nil && kv.IsScal {
					if _, err := strconv.Atoi(strings.TrimSpace(kv.Scal)); err == nil {
						kv = nil // 只有字节数、没有十六进制数据（空 blob）
					}
				}
			}
		}
		if err := writeTT(b, k, kv); err != nil {
			return err
		}
	}
	return nil
}

// encodeBuiltin：把一个内建类文档的 YAML 树（类名对应的那层 map）序列化成对象负载
func encodeBuiltin(classID int32, tree *yVal) ([]byte, error) {
	tt := loadBuiltinTT()
	c := tt[classID]
	if c == nil {
		return nil, fmt.Errorf("没有类 %d 的 typetree", classID)
	}
	var b binBuf
	if err := writeTT(&b, c.Root, tree); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func builtinClassSupported(classID int32) bool {
	_, ok := loadBuiltinTT()[classID]
	return ok
}

// yGetDocTree：在整篇场景树里取出某个文档的类名层 map
func yDocTree(d *yDoc) *yVal {
	if len(d.lines) == 0 {
		return nil
	}
	root := parseYAMLTree(d.lines)
	if root == nil || root.Map == nil {
		return nil
	}
	for _, v := range root.Map {
		return v
	}
	return nil
}

var _ = binary.LittleEndian
// yQuoteStart：判断标量是否以未闭合的引号开头（多行引号标量）
func yQuoteStart(s string) (byte, string, bool) {
	if len(s) == 0 {
		return 0, "", false
	}
	q := s[0]
	if q != '\'' && q != '"' {
		return 0, "", false
	}
	rest := s[1:]
	if _, closed := scanYQuote(rest, q); closed {
		return 0, "", false
	}
	return q, rest, true
}

// scanYQuote：在开引号之后的内容里找未转义的闭引号位置
func scanYQuote(s string, q byte) (int, bool) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if q == '\'' {
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				return i, true
			}
		} else {
			if c == '\\' {
				i++
				continue
			}
			if c == '"' {
				return i, true
			}
		}
	}
	return -1, false
}

// yFoldQuoted：按 YAML 引号标量折叠规则把多行内容合成字符串
// 相邻非空行折叠为空格，空行转为换行；续行去掉缩进。
func yFoldQuoted(buf string, q byte) string {
	raw := strings.Split(buf, "\n")
	for i := range raw {
		raw[i] = strings.TrimRight(raw[i], "\r")
	}
	var sb strings.Builder
	sb.WriteString(strings.TrimRight(raw[0], " \t"))
	empty := 0
	for _, ln := range raw[1:] {
		t := strings.TrimSpace(ln)
		if t == "" {
			empty++
			continue
		}
		t = strings.TrimLeft(ln, " \t")
		t = strings.TrimRight(t, " \t")
		if empty == 0 {
			sb.WriteByte(' ')
		} else {
			sb.WriteString(strings.Repeat("\n", empty))
		}
		sb.WriteString(t)
		empty = 0
	}
	if empty > 0 {
		sb.WriteString(strings.Repeat("\n", empty))
	}
	out := sb.String()
	if q == '\'' {
		out = strings.ReplaceAll(out, "''", "'")
	} else {
		if u, err := strconv.Unquote(`"` + out + `"`); err == nil {
			out = u
		} else {
			rep := strings.NewReplacer(`\"`, `"`, `\\`, `\`, `\n`, "\n", `\t`, "\t", `\r`, "\r")
			out = rep.Replace(out)
		}
	}
	return out
}
