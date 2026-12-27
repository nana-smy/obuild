package main

// 从编译出来的 Assembly-CSharp.dll（以及工程引用的插件 DLL、Unity 引擎托管模块）里读取
// 脚本字段布局（ECMA-335 元数据，经 System.Reflection.Metadata 只读解析），
// 供原生 SerializedFile 写入器按 Unity 的字段顺序序列化 MonoBehaviour。
//
// 输出的类型种类：
//   class：UnityEngine.Object 派生的强类型（MonoBehaviour/Component/ScriptableObject）；
//          以及 [Serializable] 的非 Object 类（如 UnityEngine.Events.UnityEvent，内联序列化）
//   struct：值类型结构体（ColorBlock / FaceInfo / Vector3 …），内联序列化
//   enum：枚举，按 32 位整数写
// 字段过滤规则与 Unity 一致：非 static/literal/const、非 [NonSerialized]，且 public 或 [SerializeField]，且字段类型可序列化。
// 引擎模块（--engine 之后的程序集）里的 UnityEngine.Object 派生类只登记 obj 标志，不输出托管字段（其布局在引擎原生代码里）。

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const layoutDumperSource = `using System;
using System.Collections.Generic;
using System.Collections.Immutable;
using System.IO;
using System.Reflection;
using System.Reflection.Metadata;
using System.Reflection.PortableExecutable;
using System.Text;

static class LayoutDumper
{
    sealed class Asm
    {
        public MetadataReader R;
        public string name;
        public string path;
        public bool engine;
        public FileStream fs;
        public PEReader pe;
    }

    sealed class TypeDefInfo
    {
        public string full, ns, name, baseFull, baseRaw;
        public TypeDefinitionHandle h;
        public int ai;
        public string kind;     // class / struct / enum
        public bool isObj;      // UnityEngine.Object 派生
        public bool isMB;
        public bool isComp;
        public bool isSO;
        public bool serializable;
    }

    static readonly List<Asm> asms = new List<Asm>();
    static readonly Dictionary<string, TypeDefInfo> defs = new Dictionary<string, TypeDefInfo>();
    static readonly Dictionary<string, bool> serCache = new Dictionary<string, bool>();

    static string Full(MetadataReader R, TypeDefinition td)
    {
        string ns = R.GetString(td.Namespace), n = R.GetString(td.Name);
        return ns.Length == 0 ? n : ns + "." + n;
    }

    static string TypeRefName(MetadataReader R, TypeReferenceHandle h)
    {
        var tr = R.GetTypeReference(h);
        string ns = R.GetString(tr.Namespace), n = R.GetString(tr.Name);
        string own = ns.Length == 0 ? n : ns + "." + n;
        if (tr.ResolutionScope.Kind == HandleKind.TypeReference)
            return TypeRefName(R, (TypeReferenceHandle)tr.ResolutionScope) + "+" + n;
        return own;
    }

    static string EntityName(MetadataReader R, EntityHandle h)
    {
        if (h.IsNil) return "";
        if (h.Kind == HandleKind.TypeDefinition)
        {
            var td = R.GetTypeDefinition((TypeDefinitionHandle)h);
            if (!td.GetDeclaringType().IsNil)
                return Full(R, R.GetTypeDefinition(td.GetDeclaringType())) + "+" + R.GetString(td.Name);
            return Full(R, td);
        }
        if (h.Kind == HandleKind.TypeReference) return TypeRefName(R, (TypeReferenceHandle)h);
        if (h.Kind == HandleKind.TypeSpecification)
        {
            var ts = R.GetTypeSpecification((TypeSpecificationHandle)h);
            return ts.DecodeSignature<string, object>(new Prov(), null);
        }
        return "";
    }

    static string Norm(string s)
    {
        if (string.IsNullOrEmpty(s)) return "";
        int i = s.IndexOf('<'); if (i >= 0) s = s.Substring(0, i);
        int j = s.LastIndexOf((char)96);
        if (j >= 0 && s.IndexOf((char)96) == j) s = s.Substring(0, j);
        return s;
    }

    sealed class Prov : ISignatureTypeProvider<string, object>
    {
        public string GetPrimitiveType(PrimitiveTypeCode c)
        {
            switch (c)
            {
                case PrimitiveTypeCode.Boolean: return "bool";
                case PrimitiveTypeCode.Char: return "char";
                case PrimitiveTypeCode.SByte: return "sbyte";
                case PrimitiveTypeCode.Byte: return "byte";
                case PrimitiveTypeCode.Int16: return "short";
                case PrimitiveTypeCode.UInt16: return "ushort";
                case PrimitiveTypeCode.Int32: return "int";
                case PrimitiveTypeCode.UInt32: return "uint";
                case PrimitiveTypeCode.Int64: return "long";
                case PrimitiveTypeCode.UInt64: return "ulong";
                case PrimitiveTypeCode.Single: return "float";
                case PrimitiveTypeCode.Double: return "double";
                case PrimitiveTypeCode.String: return "string";
                case PrimitiveTypeCode.Object: return "object";
                case PrimitiveTypeCode.Void: return "void";
                default: return c.ToString();
            }
        }
        public string GetTypeFromDefinition(MetadataReader r, TypeDefinitionHandle h, byte raw) { return EntityName(r, h); }
        public string GetTypeFromReference(MetadataReader r, TypeReferenceHandle h, byte raw) { return EntityName(r, h); }
        public string GetTypeFromSpecification(MetadataReader r, object ctx, TypeSpecificationHandle h, byte raw) { return "spec"; }
        public string GetSZArrayType(string e) { return e + "[]"; }
        public string GetArrayType(string e, ArrayShape s) { return e + "[]"; }
        public string GetByReferenceType(string e) { return e + "&"; }
        public string GetPointerType(string e) { return e + "*"; }
        public string GetGenericInstantiation(string g, ImmutableArray<string> a) { return g + "<" + string.Join(",", a) + ">"; }
        public string GetGenericTypeParameter(object ctx, int i) { return "!" + i; }
        public string GetGenericMethodParameter(object ctx, int i) { return "!!" + i; }
        public string GetFunctionPointerType(MethodSignature<string> s) { return "fnptr"; }
        public string GetModifiedType(string m, string u, bool req) { return u; }
        public string GetPinnedType(string e) { return e; }
    }

    static string AttrTypeName(MetadataReader R, CustomAttribute ca)
    {
        EntityHandle t = default(EntityHandle);
        var ch = ca.Constructor;
        if (ch.Kind == HandleKind.MemberReference) t = R.GetMemberReference((MemberReferenceHandle)ch).Parent;
        else if (ch.Kind == HandleKind.MethodDefinition) t = R.GetMethodDefinition((MethodDefinitionHandle)ch).GetDeclaringType();
        if (t.IsNil) return "";
        return EntityName(R, t);
    }

    static bool HasAttr(MetadataReader R, CustomAttributeHandleCollection attrs, string full)
    {
        foreach (var cah in attrs)
        {
            string n = AttrTypeName(R, R.GetCustomAttribute(cah));
            if (n == full || n == full + "Attribute") return true;
        }
        return false;
    }

    static bool IsPrim(string t)
    {
        switch (t)
        {
            case "bool": case "char": case "sbyte": case "byte": case "short": case "ushort":
            case "int": case "uint": case "long": case "ulong": case "float": case "double": case "string":
                return true;
        }
        return false;
    }

    static TypeDefInfo FindDef(string t)
    {
        if (string.IsNullOrEmpty(t)) return null;
        TypeDefInfo d;
        if (defs.TryGetValue(t, out d)) return d;
        string n = Norm(t);
        if (defs.TryGetValue(n, out d)) return d;
        return null;
    }

    static bool IsSerType(string t)
    {
        if (string.IsNullOrEmpty(t)) return false;
        bool v;
        if (serCache.TryGetValue(t, out v)) return v;
        serCache[t] = false;
        bool r = IsSerTypeRaw(t);
        serCache[t] = r;
        return r;
    }

    static bool IsSerTypeRaw(string t)
    {
        if (IsPrim(t)) return true;
        if (t.EndsWith("[]")) return IsSerType(t.Substring(0, t.Length - 2));
        int lt = t.IndexOf('<');
        if (lt > 0 && t.EndsWith(">"))
        {
            string g = t.Substring(0, lt);
            string argstr = t.Substring(lt + 1, t.Length - lt - 2);
            if (g == ("System.Collections.Generic.List" + (char)96 + "1") || g == "System.Collections.Generic.List")
                return IsSerType(argstr);
            return false;
        }
        if (t == "object") return false;
        // 引擎里少数内建可序列化类型的 [Serializable] 没进引用程序集的标志位（AnimationCurve 用原生布局）
        if (t == "UnityEngine.AnimationCurve" || t == "UnityEngine.Gradient") return true;
        var d = FindDef(t);
        if (d == null) return false;
        if (d.kind == "enum") return true;
        if (d.kind == "struct") return true;
        if (d.isObj) return true;
        return d.serializable;
    }

    static bool FieldSerialized(MetadataReader R, FieldDefinition fd, bool isStruct = false)
    {
        var attrs = fd.Attributes;
        if ((attrs & FieldAttributes.Static) != 0) return false;
        if ((attrs & FieldAttributes.Literal) != 0) return false;
        if ((attrs & FieldAttributes.InitOnly) != 0) return false;
        // C# 的 [NonSerialized] 编进 FieldAttributes.NotSerialized 标志位（不是自定义特性）
        if ((attrs & FieldAttributes.NotSerialized) != 0) return false;
        var ca = fd.GetCustomAttributes();
        if (HasAttr(R, ca, "System.NonSerialized")) return false;
        bool pub = (attrs & FieldAttributes.FieldAccessMask) == FieldAttributes.Public;
        bool ser = HasAttr(R, ca, "UnityEngine.SerializeField");
        return pub || ser;
    }

    static string SubstType(string tn, Dictionary<string, string> subst)
    {
        if (subst == null || subst.Count == 0 || tn.IndexOf('!') < 0) return tn;
        var sb = new StringBuilder();
        int i = 0;
        while (i < tn.Length)
        {
            if (tn[i] == '!' && i + 1 < tn.Length && tn[i + 1] != '!' && char.IsDigit(tn[i + 1]))
            {
                int j = i + 1;
                while (j < tn.Length && char.IsDigit(tn[j])) j++;
                string key = tn.Substring(i, j - i);
                string rep;
                if (subst.TryGetValue(key, out rep)) { sb.Append(rep); i = j; continue; }
            }
            sb.Append(tn[i]); i++;
        }
        return sb.ToString();
    }

    static void SplitGeneric(string s, out string baseName, out List<string> args)
    {
        args = null; baseName = s;
        int lt = s.IndexOf('<');
        if (lt < 0 || !s.EndsWith(">")) return;
        baseName = s.Substring(0, lt);
        args = new List<string>();
        string inner = s.Substring(lt + 1, s.Length - lt - 2);
        int depth = 0, start = 0;
        for (int i = 0; i < inner.Length; i++)
        {
            char c = inner[i];
            if (c == '<') depth++;
            else if (c == '>') depth--;
            else if (c == ',' && depth == 0) { args.Add(inner.Substring(start, i - start)); start = i + 1; }
        }
        args.Add(inner.Substring(start));
    }

    static Dictionary<string, bool> emptyCache = new Dictionary<string, bool>();
    static HashSet<string> emptyBusy = new HashSet<string>();
    static bool IsEmptySerClass(string t)
    {
        bool v;
        if (emptyCache.TryGetValue(t, out v)) return v;
        var d = FindDef(t);
        if (d == null || d.kind != "class" || d.isObj || !d.serializable) { emptyCache[t] = false; return false; }
        if (emptyBusy.Contains(t)) return false; // 递归自引用不当作空
        emptyBusy.Add(t);
        int cnt = 0;
        try { cnt = FieldList(d).Count; } catch { cnt = 0; }
        emptyBusy.Remove(t);
        bool e = cnt == 0;
        emptyCache[t] = e;
        return e;
    }

    static List<string[]> NativeStructFields(string full)
    {
        switch (full)
        {
            case "UnityEngine.Rect": return new List<string[]> { new[] { "m_XMin", "float" }, new[] { "m_YMin", "float" }, new[] { "m_Width", "float" }, new[] { "m_Height", "float" } };
            case "UnityEngine.RectInt": return new List<string[]> { new[] { "m_XMin", "int" }, new[] { "m_YMin", "int" }, new[] { "m_Width", "int" }, new[] { "m_Height", "int" } };
            case "UnityEngine.Vector2Int": return new List<string[]> { new[] { "m_X", "int" }, new[] { "m_Y", "int" } };
            case "UnityEngine.Vector3Int": return new List<string[]> { new[] { "m_X", "int" }, new[] { "m_Y", "int" }, new[] { "m_Z", "int" } };
            case "UnityEngine.LayerMask": return new List<string[]> { new[] { "m_Mask", "int" } };
            case "UnityEngine.Bounds": return new List<string[]> { new[] { "m_Center", "UnityEngine.Vector3" }, new[] { "m_Extents", "UnityEngine.Vector3" } };
            case "TMPro.TMP_Offset": return new List<string[]> { new[] { "m_Left", "float" }, new[] { "m_Right", "float" }, new[] { "m_Top", "float" }, new[] { "m_Bottom", "float" } };
            case "UnityEngine.Color32": return new List<string[]> { new[] { "r", "byte" }, new[] { "g", "byte" }, new[] { "b", "byte" }, new[] { "a", "byte" } };
        }
        return null;
    }

    // FieldList：沿基类链收集可序列化字段；泛型基类（如 Obs<T>/Local<T>）按实参替换 !0、!1…
    static List<string[]> FieldList(TypeDefInfo t)
    {
        // RectOffset 在项目 CoreModule 里只剩 m_Ptr(NotSerialized)；Unity 原生布局是 4 个 int 内联
        if (t.full == "UnityEngine.RectOffset")
            return new List<string[]> { new string[] { "m_Left", "int" }, new string[] { "m_Right", "int" }, new string[] { "m_Top", "int" }, new string[] { "m_Bottom", "int" } };
        // Unity 原生结构体：C++ 传输层直接按固定布局读写（DLL 里这些字段是 private，不能套用[SerializeField]规则，也不能把其余 private 字段算进去，如 Color32.rgba）
        var nf = NativeStructFields(t.full);
        if (nf != null) return nf;
        var stack = new List<KeyValuePair<TypeDefInfo, Dictionary<string, string>>>();
        var cur = t;
        Dictionary<string, string> curSubst = new Dictionary<string, string>();
        int guard = 0;
        while (cur != null && guard++ < 24)
        {
            stack.Add(new KeyValuePair<TypeDefInfo, Dictionary<string, string>>(cur, curSubst));
            string bname; List<string> args;
            SplitGeneric(cur.baseRaw ?? cur.baseFull, out bname, out args);
            string key = Norm(bname);
            if (!defs.ContainsKey(key)) break;
            var nb = defs[key];
            var nsubst = new Dictionary<string, string>();
            if (args != null)
                for (int i = 0; i < args.Count; i++) nsubst["!" + i] = SubstType(args[i].Trim(), curSubst);
            cur = nb; curSubst = nsubst;
        }
        var res = new List<string[]>();
        for (int i = stack.Count - 1; i >= 0; i--)
        {
            var info = stack[i].Key;
            var subst = stack[i].Value;
            var R = asms[info.ai].R;
            var td = R.GetTypeDefinition(info.h);
            foreach (var fh in td.GetFields())
            {
                var fd = R.GetFieldDefinition(fh);
                string fname = R.GetString(fd.Name);
                // 项目 DLL 漏了 [SerializeField] 的引擎字段（但运行时序列化一定包含）
                bool forceF = (info.full == "UnityEngine.Events.PersistentCall" && fname == "m_Target") ||
                              (info.full == "UnityEngine.Events.ArgumentCache" && fname == "m_ObjectArgument");
                if (!forceF && !FieldSerialized(R, fd)) continue;
                string tn = fd.DecodeSignature<string, object>(new Prov(), null);
                tn = SubstType(tn, subst);
                if (tn.Contains("!")) continue; // 仍有未解析泛型参数
                // 项目 DLL 的引元数据里没有 UnityEngine.Object 类型定义，强制字段直接按 PPtr(Object) 处理
                if (forceF) { res.Add(new string[] { fname, "UnityEngine.Object" }); continue; }
                if (!IsSerType(tn)) continue;
                if (IsEmptySerClass(tn)) continue; // Unity 不序列化没有任何可序列化字段的 [Serializable] 类字段
                res.Add(new string[] { fname, tn });
            }
        }
        return res;
    }

    static string Esc(string s) { return s.Replace("\\", "\\\\").Replace("\"", "\\\""); }

    static int Main(string[] args)
    {
        bool engineMode = false;
        var files = new List<KeyValuePair<string, bool>>();
        foreach (var arg in args)
        {
            if (arg == "--engine") { engineMode = true; continue; }
            if (Directory.Exists(arg))
            {
                foreach (var f in Directory.GetFiles(arg, "*.dll")) files.Add(new KeyValuePair<string, bool>(f, engineMode));
            }
            else if (File.Exists(arg)) files.Add(new KeyValuePair<string, bool>(arg, engineMode));
        }
        foreach (var fe in files)
        {
            var arg = fe.Key;
            try
            {
                var fs = File.OpenRead(arg);
                var pe = new PEReader(fs);
                var R = pe.GetMetadataReader();
                var a = new Asm { R = R, path = arg, engine = fe.Value, fs = fs, pe = pe };
                try { a.name = R.GetString(R.GetAssemblyDefinition().Name); } catch { a.name = Path.GetFileNameWithoutExtension(arg); }
                asms.Add(a);
            }
            catch { }
        }
        // 首次登记优先：参数顺序 = Assembly-CSharp、插件、引擎模块
        foreach (var a in asms)
        {
            foreach (var h in a.R.TypeDefinitions)
            {
                var td = a.R.GetTypeDefinition(h);
                string full = EntityName(a.R, h);
                string key = Norm(full);
                if (defs.ContainsKey(key)) continue;
                string braw = EntityName(a.R, td.BaseType);
                var info = new TypeDefInfo
                {
                    full = full, ns = a.R.GetString(td.Namespace), name = a.R.GetString(td.Name),
                    baseFull = Norm(braw), baseRaw = braw, h = h, ai = asms.IndexOf(a)
                };
                defs[key] = info;
            }
        }
        foreach (var t in defs.Values)
        {
            if (t.baseFull == "System.Enum") { t.kind = "enum"; continue; }
            if (t.baseFull == "System.ValueType") { t.kind = "struct"; continue; }
            t.kind = "class";
            string cur = t.baseFull; int guard = 0;
            while (cur.Length > 0 && guard++ < 24)
            {
                if (cur == "UnityEngine.MonoBehaviour") { t.isMB = true; t.isComp = true; t.isObj = true; break; }
                if (cur == "UnityEngine.Component") { t.isComp = true; t.isObj = true; break; }
                if (cur == "UnityEngine.ScriptableObject") { t.isSO = true; t.isObj = true; break; }
                if (cur == "UnityEngine.Object") { t.isObj = true; break; }
                if (defs.ContainsKey(cur)) cur = defs[cur].baseFull; else break;
            }
            if (!t.isObj)
            {
                var a = asms[t.ai];
                var td = a.R.GetTypeDefinition(t.h);
                // C# 的 [Serializable] 编进 TypeAttributes.Serializable 标志位（不是自定义特性），两种都判
                t.serializable = ((td.Attributes & TypeAttributes.Serializable) != 0) || HasAttr(a.R, td.GetCustomAttributes(), "System.Serializable");
            }
        }
        var sb = new StringBuilder();
        sb.Append("{\"types\":{");
        bool first = true;
        foreach (var a in asms)
        {
            int ai = asms.IndexOf(a);
            foreach (var h in a.R.TypeDefinitions)
            {
                string full = EntityName(a.R, h);
                string key = Norm(full);
                var t = defs[key];
                if (t.ai != ai || t.full != full) continue;
                if (t.kind == "class" && !t.isObj && !t.serializable) continue; // 普通类不参与序列化
                bool dumpFields = !(a.engine && t.isObj); // 引擎 UnityEngine.Object 派生类没有托管序列化布局
                List<string[]> fl = new List<string[]>();
                if (dumpFields && t.kind != "enum") fl = FieldList(t);
                string rawDbg = Environment.GetEnvironmentVariable("LAYOUT_DUMP_RAW");
                if (!string.IsNullOrEmpty(rawDbg) && (t.full == rawDbg || t.full.StartsWith(rawDbg + "+") || (t.baseFull != null && t.baseFull.StartsWith(rawDbg)))) {
                    var R2 = asms[t.ai].R;
                    var td2 = R2.GetTypeDefinition(t.h);
                    foreach (var fh2 in td2.GetFields()) {
                        var fd2 = R2.GetFieldDefinition(fh2);
                        string tn2 = fd2.DecodeSignature<string, object>(new Prov(), null);
                        bool kept = false;
                        foreach (var e in fl) if (e[0] == R2.GetString(fd2.Name)) kept = true;
                        Console.Error.WriteLine("RAW " + t.full + " :: " + R2.GetString(fd2.Name) + " : " + tn2 + " attrs=" + fd2.Attributes + " kept=" + kept);
                    }
                }
                if (!first) sb.Append(",");
                first = false;
                sb.Append("\"").Append(Esc(t.full)).Append("\":{\"kind\":\"").Append(t.kind).Append("\",\"mb\":").Append(t.isMB ? "true" : "false")
                  .Append(",\"obj\":").Append(t.isObj ? "true" : "false")
                  .Append(",\"so\":").Append(t.isSO ? "true" : "false")
                  .Append(",\"ser\":").Append(t.serializable ? "true" : "false")
                  .Append(",\"asm\":\"").Append(Esc(a.name)).Append("\",\"base\":\"").Append(Esc(t.baseFull)).Append("\",\"fields\":[");
                for (int i = 0; i < fl.Count; i++)
                {
                    if (i > 0) sb.Append(",");
                    sb.Append("[\"").Append(Esc(fl[i][0])).Append("\",\"").Append(Esc(fl[i][1])).Append("\"]");
                }
                sb.Append("]}");
            }
        }
        sb.Append("}}");
        Console.Out.Write(sb.ToString());
        return 0;
    }
}
`

type fieldLayout struct {
	Name string
	Type string
}

// UnmarshalJSON：接受 ["name","type"] 数组形式
func (f *fieldLayout) UnmarshalJSON(b []byte) error {
	var arr []string
	if err := json.Unmarshal(b, &arr); err == nil && len(arr) == 2 {
		f.Name, f.Type = arr[0], arr[1]
		return nil
	}
	type plain struct {
		Name string `json:"name"`
		Type string `json:"type"`
	}
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	f.Name, f.Type = p.Name, p.Type
	return nil
}

type typeLayout struct {
	Kind   string `json:"kind"` // class / struct / enum
	MB     bool
	Obj    bool   `json:"obj"`
	SO     bool   `json:"so"`
	Ser    bool   `json:"ser"`
	Asm    string `json:"asm"`
	Base   string `json:"base"`
	Fields []fieldLayout
}

type layoutMap struct {
	Types map[string]*typeLayout `json:"types"`
}

// loadAssemblyLayouts：编译 layoutDumper 并解析 Assembly-CSharp.dll、额外插件 DLL，以及（若提供）引擎模块目录
func loadAssemblyLayouts(r *runtimeInfo, compiledDir, workDir string, extraDLLs ...string) (*layoutMap, error) {
	asm := filepath.Join(compiledDir, "Assembly-CSharp.dll")
	if _, err := os.Stat(asm); err != nil && len(extraDLLs) == 0 {
		return nil, fmt.Errorf("缺少 %s", asm)
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return nil, err
	}
	cs := filepath.Join(workDir, "LayoutDumper.cs")
	if err := os.WriteFile(cs, []byte(layoutDumperSource), 0o644); err != nil {
		return nil, err
	}
	csc := filepath.Join(r.Data, "DotNetSdkRoslyn", "csc.dll")
	dotnet := filepath.Join(r.Data, "NetCoreRuntime", "dotnet")
	sharedRoot := filepath.Join(r.Data, "NetCoreRuntime", "shared", "Microsoft.NETCore.App")
	ents, err := os.ReadDir(sharedRoot)
	if err != nil || len(ents) == 0 {
		return nil, fmt.Errorf("找不到 NetCore 共享框架目录 %s", sharedRoot)
	}
	fwVer := ents[0].Name()
	fwDir := filepath.Join(sharedRoot, fwVer)
	refs, _ := filepath.Glob(filepath.Join(fwDir, "*.dll"))
	sort.Strings(refs)
	rsp := filepath.Join(workDir, "LayoutDumper.rsp")
	var rb strings.Builder
	rb.WriteString("-nologo -nostdlib+ -target:exe -langversion:9.0 -deterministic -nowarn:0618,1701,1702\n")
	for _, rf := range refs {
		rb.WriteString("-r:\"" + rf + "\"\n")
	}
	rb.WriteString("\"" + cs + "\"\n")
	if err := os.WriteFile(rsp, []byte(rb.String()), 0o644); err != nil {
		return nil, err
	}
	env := append(os.Environ(), "DOTNET_ROOT="+filepath.Join(r.Data, "NetCoreRuntime"), "DOTNET_CLI_TELEMETRY_OPTOUT=1", "DOTNET_NOLOGO=1", "HOME="+os.Getenv("HOME"))
	dll := filepath.Join(workDir, "LayoutDumper.dll")
	cmd := exec.Command(dotnet, csc, "@"+rsp, "-out:"+dll)
	cmd.Env = env
	cmd.Dir = workDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("编译 LayoutDumper 失败: %v: %s", err, truncateStr(string(out), 400))
	}
	rc := fmt.Sprintf(`{"runtimeOptions":{"tfm":"net6.0","framework":{"name":"Microsoft.NETCore.App","version":"%s"}}}`, fwVer)
	_ = os.WriteFile(filepath.Join(workDir, "LayoutDumper.runtimeconfig.json"), []byte(rc), 0o644)
	dargs := []string{dll}
	if _, serr := os.Stat(asm); serr == nil {
		dargs = append(dargs, asm)
	}
	seen := map[string]bool{}
	for _, e := range extraDLLs {
		if _, serr := os.Stat(e); serr != nil || seen[e] {
			continue
		}
		seen[e] = true
		dargs = append(dargs, e)
	}
	// 引擎模块目录（优先运行时安装的托管模块）
	for _, cand := range []string{
		filepath.Join(r.Data, "Managed", "UnityEngine"),
		filepath.Join(filepath.Dir(compiledDir), "Managed"),
	} {
		if st, serr := os.Stat(cand); serr == nil && st.IsDir() {
			dargs = append(dargs, "--engine", cand)
			break
		}
	}
	cmd2 := exec.Command(dotnet, dargs...)
	cmd2.Env = env
	cmd2.Dir = workDir
	out2, err := cmd2.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("运行 LayoutDumper 失败: %s", truncateStr(string(ee.Stderr), 300))
		}
		return nil, err
	}
	lm := &layoutMap{}
	if err := json.Unmarshal(out2, lm); err != nil {
		return nil, fmt.Errorf("LayoutDumper 输出不是合法 JSON: %v", err)
	}
	if lm.Types == nil {
		lm.Types = map[string]*typeLayout{}
	}
	if os.Getenv("OBUILD_DBG_DLLSCRIPTS") != "" {
		fmt.Printf("  [DBG layout] types=%d asm=%q data=%q\n", len(lm.Types), filepath.Join(r.Data, "Managed", "UnityEngine"), r.Data)
		if t := lm.Types["TMPro.TMP_FontAsset"]; t != nil {
			fmt.Printf("  [DBG layout] TMP_FontAsset fields=%d\n", len(t.Fields))
		}
	}
	// UnityEngine.Object：引擎基类，序列化成 PPtr(12B)；布局表里可能没有它的定义
	if lm.Types["UnityEngine.Object"] == nil {
		lm.Types["UnityEngine.Object"] = &typeLayout{Kind: "class", Obj: true}
	}
	return lm, nil
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}