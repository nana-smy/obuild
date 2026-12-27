// shader_ipc.go — UnityShaderCompiler 的本地 IPC 客户端（Go 实现，不依赖 Unity 编辑器进程）
//
// Unity 的编辑器在编译 shader 时，会用本地 Unix 套接字把 Data/Tools/UnityShaderCompiler
// 作为子进程拉起来，再由编辑器一侧监听、接受它回调的连接，并逐条发送 compileSnippet 请求。
// 这里实现的是"编辑器那一侧"的协议：监听 → 启动编译器 → 接受连接 → initializeCompiler →
// 循环 compileSnippet → shutdown。
//
// 适配的是 Unity 2022.3.62f3c1：协议号 0xfc04c230、能力表 26 项、compileSnippet 请求在
// disabled 列表后是 keywords_off(int32) 后直接进入 flags，没有新版本里的 constants 字段。
//
// 线协议（每条数据项之前都有 4 字节标记 0x0c0bd1e4，小端）：
//
//	marker[4] + int32 LE      整数
//	marker[4] + uint64 LE     长整数（也用作长度）
//	marker[4] + len(u64) + 字节串
//
// 连接建立后，编译器先发一条空串作为问候；随后客户端发送 initializeCompiler 请求，编译器回
// 协议版本（必须为 0xf404c210）以及 29 组 (u64 capabilities, i32) 能力表。
// 一次 compileSnippet 的回复是一串反射文本行，直到出现 "shader: 1" 或 "shader: 0"，
// 然后是 int32 program_type 与一段二进制程序。
package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

var shaderWireMarker = [4]byte{0xe4, 0xd1, 0x0b, 0x0c}

const shaderCompilerExpectedProtocol uint32 = 0xf404c210
const shaderCompilerPlatforms = 29

const (
	shaderCompilerProtocol22 uint32 = 0xfc04c230
	shaderCompilerCaps22     = 26
)

// shaderCompiler 是一个活着的 UnityShaderCompiler 子进程及其套接字连接。
type shaderCompiler struct {
	cmd          *exec.Cmd
	conn         net.Conn
	Capabilities []uint64
	protocol     uint32
	timeout      time.Duration
}

// shaderSnippetRequest 对应编译器 compileSnippet 请求的字段顺序（与逆向协议一致）。
type shaderSnippetRequest struct {
	Source         []byte
	AssetDirectory string
	AssetName      string
	ShaderName     string
	PassName       string
	Options        [2]int32
	BuildTarget    int32
	Reserved       int32
	Enabled        []string
	Keywords       []string
	Disabled       []string
	KeywordsOff    uint32
	Constants      string
	Flags          uint64
	Language       int32
	Program        int32
	Platform       uint32
	Requirements   uint64
	ProgramMask    uint32
	StartLine      int32
	Toolchain      int32
}

type shaderSnippetReply struct {
	Lines       [][]byte
	Compiled    bool
	ProgramType int32
	Program     []byte
}

func putWireInt(buf *[]byte, v int32) {
	*buf = append(*buf, shaderWireMarker[:]...)
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], uint32(v))
	*buf = append(*buf, b[:]...)
}

func putWireLong(buf *[]byte, v uint64) {
	*buf = append(*buf, shaderWireMarker[:]...)
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], v)
	*buf = append(*buf, b[:]...)
}

func putWireText(buf *[]byte, text []byte) {
	putWireLong(buf, uint64(len(text)))
	*buf = append(*buf, text...)
}

func putWireList(buf *[]byte, items []string) {
	putWireInt(buf, int32(len(items)))
	for _, it := range items {
		putWireText(buf, []byte(it))
	}
}

// encode 把请求编码成线格式（不含前置命令名 c:compileSnippet）。
func (r *shaderSnippetRequest) encode() []byte {
	var out []byte
	putWireText(&out, r.Source)
	putWireText(&out, []byte(r.AssetDirectory))
	putWireText(&out, []byte(r.AssetName))
	putWireText(&out, []byte(r.ShaderName))
	putWireText(&out, []byte(r.PassName))
	putWireInt(&out, r.Options[0])
	putWireInt(&out, r.Options[1])
	putWireInt(&out, r.BuildTarget)
	putWireInt(&out, r.Reserved)
	putWireList(&out, r.Enabled)
	putWireList(&out, r.Keywords)
	putWireList(&out, r.Disabled)
	// 2022.3.62f3c1（协议 0xfc04c230）在 disabled 列表后直接跟 keywords_off（int32），
	// 没有较新版本（6000.x）的 constants 字符串字段，再往后依次是 flags 等字段。
	putWireInt(&out, int32(r.KeywordsOff))
	putWireLong(&out, r.Flags)
	putWireInt(&out, r.Language)
	putWireInt(&out, r.Program)
	putWireInt(&out, int32(r.Platform))
	putWireLong(&out, r.Requirements)
	putWireInt(&out, int32(r.ProgramMask))
	putWireInt(&out, r.StartLine)
	putWireInt(&out, r.Toolchain)
	return out
}

// startShaderCompiler 在 dataDir 下寻找 Data/Tools/UnityShaderCompiler 并拉起它。
// projectDir 作为编译器工作目录（include 相对路径按它解析）。
func startShaderCompiler(dataDir, projectDir, logDir string, timeout time.Duration) (*shaderCompiler, error) {
	dataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, err
	}
	exe := filepath.Join(dataDir, "Tools", "UnityShaderCompiler")
	st, err := os.Stat(exe)
	if err != nil {
		return nil, fmt.Errorf("找不到 UnityShaderCompiler: %w", err)
	}
	if st.IsDir() || st.Mode()&0o111 == 0 {
		return nil, fmt.Errorf("%s 不是可执行文件", exe)
	}
	if logDir == "" {
		logDir = os.TempDir()
	}
	_ = os.MkdirAll(logDir, 0o755)
	name := fmt.Sprintf("ShaderCompilerIPC-%d-%d", os.Getpid(), time.Now().UnixNano())
	sockPath := filepath.Join("/tmp", "Unity-"+name+".sock")
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("监听着色器编译器套接字失败: %w", err)
	}
	defer os.Remove(sockPath)
	defer ln.Close()

	args := []string{
		dataDir,
		filepath.Join(logDir, "shadercompiler.log"),
		"0",
		"-local-ipc-stream=" + name,
		filepath.Join(dataDir, "PlaybackEngines"),
		"-no-job-workers",
	}
	cmd := exec.Command(exe, args...)
	cmd.Dir = projectDir
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	// 让编译器自成会话（与逆向社会实现一致，便于整组结束）
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 UnityShaderCompiler 失败: %w", err)
	}

	type acceptResult struct {
		conn net.Conn
		err  error
	}
	ch := make(chan acceptResult, 1)
	go func() {
		c, e := ln.Accept()
		ch <- acceptResult{c, e}
	}()

	var conn net.Conn
	deadline := time.After(timeout)
	for conn == nil {
		select {
		case r := <-ch:
			if r.err != nil {
				_ = killShaderProcess(cmd)
				return nil, fmt.Errorf("接受 UnityShaderCompiler 连接失败: %w", r.err)
			}
			conn = r.conn
		case <-deadline:
			_ = killShaderProcess(cmd)
			return nil, fmt.Errorf("等待 UnityShaderCompiler 连接超时（%s）", timeout)
		default:
			if cmd.ProcessState != nil {
				_ = killShaderProcess(cmd)
				return nil, fmt.Errorf("UnityShaderCompiler 提前退出")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	sc := &shaderCompiler{cmd: cmd, conn: conn, timeout: timeout}
	// 编译器先发一条空串作为问候
	greet, err := sc.readText()
	if err != nil {
		sc.Close()
		return nil, fmt.Errorf("读问候失败: %w", err)
	}
	if len(greet) != 0 {
		sc.Close()
		return nil, fmt.Errorf("UnityShaderCompiler 初始化失败: %s", string(greet))
	}
	if err := sc.initialize(dataDir); err != nil {
		sc.Close()
		return nil, err
	}
	return sc, nil
}

func (sc *shaderCompiler) initialize(dataDir string) error {
	var buf []byte
	putWireText(&buf, []byte("c:initializeCompiler"))
	putWireInt(&buf, 2) // include 根数量：先工程，再引擎 CGIncludes
	putWireText(&buf, []byte("."))
	cgIncludes := filepath.Join(dataDir, "CGIncludes")
	if _, err := os.Stat(cgIncludes); err != nil {
		cgIncludes = filepath.Join(dataDir, "Resources", "CGIncludes")
	}
	putWireText(&buf, []byte(cgIncludes))
	putWireInt(&buf, 0) // 无重定向 include 目录
	putWireText(&buf, []byte(`{"globalenvvar":{}}`))
	if err := sc.write(buf); err != nil {
		return err
	}
	ver, err := sc.readInt()
	if err != nil {
		return fmt.Errorf("读协议版本失败: %w", err)
	}
	sc.protocol = uint32(ver)
	// 2022.3.62f3c1（协议 0xfc04c230）能力表固定 26 条，直接读满，避免每条启动都等读超时。
	if sc.protocol == shaderCompilerProtocol22 {
		for i := 0; i < shaderCompilerCaps22; i++ {
			capb, err := sc.readLong()
			if err != nil {
				return fmt.Errorf("读能力表[%d]失败: %w", i, err)
			}
			if _, err := sc.readInt(); err != nil {
				return fmt.Errorf("读能力表[%d]失败: %w", i, err)
			}
			sc.Capabilities = append(sc.Capabilities, capb)
		}
		return nil
	}
	// 不同 Unity 小版本协议号会变（2022.3.62f3c1 为 0xfc04c230），帧格式一致，仅记录不拒绝。
	// 能力表条目数随版本不同（2022.3.62f3c1 为 26 条，较新编辑器 29 条）。
	// 读满一组 (u64, i32) 后若不再有数据（短暂读超时），即视为表结束。
	savedTimeout := sc.timeout
	capTimeout := 2 * time.Second
	if savedTimeout > 0 && savedTimeout < capTimeout {
		capTimeout = savedTimeout
	}
	sc.timeout = capTimeout
	defer func() { sc.timeout = savedTimeout }()
	for {
		capb, err := sc.readLong()
		if err != nil {
			if isNetTimeout(err) && len(sc.Capabilities) > 0 {
				break
			}
			return fmt.Errorf("读能力表[%d]失败: %w", len(sc.Capabilities), err)
		}
		if _, err := sc.readInt(); err != nil {
			return fmt.Errorf("读能力表[%d]失败: %w", len(sc.Capabilities), err)
		}
		sc.Capabilities = append(sc.Capabilities, capb)
		if len(sc.Capabilities) > 256 {
			return fmt.Errorf("能力表条目过多")
		}
	}
	return nil
}

func (sc *shaderCompiler) readExact(n int) ([]byte, error) {
	buf := make([]byte, n)
	_ = sc.conn.SetReadDeadline(time.Now().Add(sc.timeout))
	if _, err := io.ReadFull(sc.conn, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func (sc *shaderCompiler) marker() error {
	m, err := sc.readExact(4)
	if err != nil {
		return err
	}
	if m[0] != shaderWireMarker[0] || m[1] != shaderWireMarker[1] || m[2] != shaderWireMarker[2] || m[3] != shaderWireMarker[3] {
		return fmt.Errorf("UnityShaderCompiler 回复帧标记不符: %x", m)
	}
	return nil
}

func (sc *shaderCompiler) readInt() (int32, error) {
	if err := sc.marker(); err != nil {
		return 0, err
	}
	b, err := sc.readExact(4)
	if err != nil {
		return 0, err
	}
	return int32(binary.LittleEndian.Uint32(b)), nil
}

func (sc *shaderCompiler) readLong() (uint64, error) {
	if err := sc.marker(); err != nil {
		return 0, err
	}
	b, err := sc.readExact(8)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b), nil
}

func (sc *shaderCompiler) readText() ([]byte, error) {
	n, err := sc.readLong()
	if err != nil {
		return nil, err
	}
	if n > 256<<20 {
		return nil, fmt.Errorf("UnityShaderCompiler 回复项过大: %d 字节", n)
	}
	if n == 0 {
		return []byte{}, nil
	}
	return sc.readExact(int(n))
}

func (sc *shaderCompiler) write(b []byte) error {
	_ = sc.conn.SetWriteDeadline(time.Now().Add(sc.timeout))
	_, err := sc.conn.Write(b)
	return err
}

// Compile 发送一次 compileSnippet 并读出回复。
func (sc *shaderCompiler) Compile(req *shaderSnippetRequest) (*shaderSnippetReply, error) {
	buf := []byte{}
	putWireText(&buf, []byte("c:compileSnippet"))
	buf = append(buf, req.encode()...)
	if err := sc.write(buf); err != nil {
		return nil, fmt.Errorf("写 compileSnippet 失败: %w", err)
	}
	rep := &shaderSnippetReply{}
	for {
		line, err := sc.readText()
		if err != nil {
			return nil, fmt.Errorf("读编译回复失败: %w", err)
		}
		if len(line) >= 8 && string(line[:8]) == "shader: " {
			rep.Compiled = len(line) == 9 && line[8] == '1'
			break
		}
		rep.Lines = append(rep.Lines, line)
		if len(rep.Lines) > 1<<20 {
			return nil, fmt.Errorf("回复文本行过多")
		}
	}
	pt, err := sc.readInt()
	if err != nil {
		return nil, fmt.Errorf("读 program_type 失败: %w", err)
	}
	rep.ProgramType = pt
	prog, err := sc.readText()
	if err != nil {
		return nil, fmt.Errorf("读程序字节失败: %w", err)
	}
	rep.Program = prog
	return rep, nil
}

// Close 请求编译器自行退出，超时则整组杀掉。
func (sc *shaderCompiler) Close() {
	if sc == nil {
		return
	}
	if sc.conn != nil {
		var buf []byte
		putWireText(&buf, []byte("c:shutdown"))
		_ = sc.conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
		_, _ = sc.conn.Write(buf)
		_ = sc.conn.Close()
	}
	if sc.cmd != nil && sc.cmd.Process != nil {
		done := make(chan struct{})
		go func() {
			_ = sc.cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			_ = killShaderProcess(sc.cmd)
		}
	}
	sc.conn = nil
}

func killShaderProcess(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	// 编译器自成会话，进程组号等于其 pid
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	return nil
}

func isNetTimeout(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return os.IsTimeout(err)
}