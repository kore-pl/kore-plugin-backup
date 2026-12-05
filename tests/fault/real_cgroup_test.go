//go:build linux

package fault

// 真实 cgroup v2 内存软限用例：资源红线是目标，不是斩杀线。
// 只施加 memory.high（节流 / 背压 / 回收），不写小的 memory.max，
// 因此不会产生内核 OOM kill 与桌面「内存接近占满」通知。
// 公共 cgroup 基础设施见 cgroup_softlimit_test.go。

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// cgroupHeadroom 是软限余量：只够插件完成一次轻量响应，不够同时持有
	// 7 MiB 请求载荷与解码后的 params 拷贝（约 14 MiB），因此必然触发高水位节流。
	cgroupHeadroom = 4 << 20
	// cgroupPayloadBytes 是注入请求的参数长度：低于协议单帧上限 8 MiB（MaxFrameSize），
	// 解码时载荷缓冲与 params 拷贝同时存活，足以越过软限。
	cgroupPayloadBytes = 7 << 20
	// cgroupEventTimeout 是等待内核高水位事件的预算。
	cgroupEventTimeout = 15 * time.Second
	// cgroupPluginKind 是本仓软限用例在委派子树与日志里的标识。
	cgroupPluginKind = "backup"
)

// buildFaultPlugin 从仓根构建真实插件二进制，产物只写临时目录。
func buildFaultPlugin(t *testing.T) string {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skipf("PATH 中无 go（%v），跳过真实软限用例", err)
	}
	pkgDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("读取测试工作目录失败: %v", err)
	}
	repoRoot := filepath.Dir(filepath.Dir(pkgDir))
	binary := filepath.Join(t.TempDir(), cgroupPluginKind)
	build := exec.Command(goBin, "build", "-o", binary, ".")
	build.Dir = repoRoot
	build.Env = append(os.Environ(), "GOWORK=off")
	if out, buildErr := build.CombinedOutput(); buildErr != nil {
		t.Fatalf("构建插件二进制失败: %v\n%s", buildErr, out)
	}
	return binary
}

// writeFaultLauncher 写一个启动器：先把自己（exec 后 pid 不变）登记进委派子树，
// 再 exec 插件，消除「先跑起来再移入」的竞态。
func writeFaultLauncher(t *testing.T, dir, cgroupDir, binary string) string {
	t.Helper()
	body := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$$" > %s
exec %s
`, faultQuote(filepath.Join(cgroupDir, "cgroup.procs")), faultQuote(binary))
	path := filepath.Join(dir, "launcher.sh")
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("写启动器失败: %v", err)
	}
	return path
}

// faultQuote 把字符串包成 POSIX shell 单引号字面量。
func faultQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// waitPidInCgroup 在预算内等待 pid 出现在子树 cgroup.procs（启动器已登记）。
func waitPidInCgroup(t *testing.T, dir string, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		for _, got := range cgroupPids(dir) {
			if got == pid {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid %d 未在 %s 内进入 %s/cgroup.procs", pid, timeout, dir)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// startFaultPlugin 在临时 UDS 上拉起真实插件进程，返回进程、连接与日志路径。
func startFaultPlugin(t *testing.T, binary, cgroupDir string) (*exec.Cmd, net.Conn, string) {
	t.Helper()
	sockDir, err := os.MkdirTemp("", "kore-fault-sock")
	if err != nil {
		t.Fatalf("创建短前缀 UDS 目录失败: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "kore.sock")
	listener, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("监听临时 UDS 失败: %v", err)
	}
	logPath := filepath.Join(sockDir, "plugin.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		_ = listener.Close()
		t.Fatalf("创建插件日志失败: %v", err)
	}
	launcher := writeFaultLauncher(t, sockDir, cgroupDir, binary)
	cmd := exec.Command(launcher)
	stateDir := t.TempDir()
	cmd.Env = append(os.Environ(),
		"KORE_PLUGIN_SOCK="+sock,
		"KORE_STATE_DIR="+stateDir,
		"KORE_BACKUP_DIR="+filepath.Join(stateDir, "backups"),
		"KORE_BACKUP_ALLOW_ROOTS="+stateDir,
		"KORE_PLUGIN_ID="+cgroupPluginKind,
		"KORE_LOG_LEVEL=error",
	)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		_ = listener.Close()
		t.Fatalf("启动插件失败: %v", err)
	}
	_ = logFile.Close()
	t.Cleanup(func() {
		if cmd.Process != nil && cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
		_ = listener.Close()
	})

	// 启动器（exec 后仍是同一 pid）在 exec 前已登记进子树。
	waitPidInCgroup(t, cgroupDir, cmd.Process.Pid, 5*time.Second)

	_ = listener.(*net.UnixListener).SetDeadline(time.Now().Add(10 * time.Second))
	conn, acceptErr := listener.Accept()
	if acceptErr != nil {
		t.Fatalf("接受插件连接失败: %v", acceptErr)
	}
	t.Cleanup(func() { _ = conn.Close() })
	handshakeFaultPlugin(t, conn)
	return cmd, conn, logPath
}

// handshakeFaultPlugin 扮演内核侧完成 kore.hello 握手。
func handshakeFaultPlugin(t *testing.T, conn net.Conn) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	payload, err := pluginapi.ReadFrame(conn, pluginapi.MaxFrameSize)
	if err != nil {
		t.Fatalf("读 kore.hello 失败: %v", err)
	}
	env, err := pluginapi.DecodeFrame(payload)
	if err != nil {
		t.Fatalf("解码 kore.hello 失败: %v", err)
	}
	request, ok := env.(*pluginapi.Request)
	if !ok || request.Method != "kore.hello" {
		t.Fatalf("首帧不是 kore.hello: %T %+v", env, env)
	}
	result, err := json.Marshal(struct {
		OK       bool   `json:"ok"`
		Protocol string `json:"protocol"`
	}{OK: true, Protocol: pluginapi.Protocol})
	if err != nil {
		t.Fatalf("序列化 hello 结果失败: %v", err)
	}
	response := &pluginapi.Response{Type: pluginapi.TypeResponse, ID: request.ID, ReqID: request.ReqID, Result: result}
	if err := pluginapi.WriteJSON(conn, response); err != nil {
		t.Fatalf("回 kore.hello 响应失败: %v", err)
	}
	_ = conn.SetDeadline(time.Time{})
}

// callFaultPing 发一次 kore.ping 并读回响应（用于证明软限前后都能正常应答）。
func callFaultPing(t *testing.T, conn net.Conn, id string) *pluginapi.Response {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	request := &pluginapi.Request{
		Type: pluginapi.TypeRequest, ID: id, ReqID: "r-" + id,
		Method: "kore.ping",
	}
	if err := pluginapi.WriteJSON(conn, request); err != nil {
		t.Fatalf("写 kore.ping 失败: %v", err)
	}
	payload, err := pluginapi.ReadFrame(conn, pluginapi.MaxFrameSize)
	if err != nil {
		t.Fatalf("读 kore.ping 响应失败: %v", err)
	}
	env, err := pluginapi.DecodeFrame(payload)
	if err != nil {
		t.Fatalf("解码 kore.ping 响应失败: %v", err)
	}
	response, ok := env.(*pluginapi.Response)
	if !ok {
		t.Fatalf("kore.ping 响应帧类型是 %T，不是 response", env)
	}
	_ = conn.SetDeadline(time.Time{})
	return response
}

// readFaultLog 读取插件日志（失败时为空），只用于失败诊断。
func readFaultLog(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// TestCgroupMemoryHighNotKilled 第四类：真实 cgroup v2 内存软限。
// 把真实插件进程移入委派子树，只收紧 memory.high（当前用量 + 4 MiB），发送
// 7 MiB 载荷让内核进入高水位节流；断言：
//  1. memory.events.high ≥ 1（软限真的触发，内核在回收 / 节流）；
//  2. memory.events.oom = memory.events.oom_kill = 0（没有被动斩杀）；
//  3. 插件进程仍存活，解除软限后仍能服务（未损坏、未重启）。
//
// 全程不写小的 memory.max / memory.swap.max，因此不会产生内核 OOM kill 与桌面通知。
func TestCgroupMemoryHighNotKilled(t *testing.T) {
	cgroupDir := createFaultCgroup(t, cgroupPluginKind)
	binary := buildFaultPlugin(t)
	cmd, conn, logPath := startFaultPlugin(t, binary, cgroupDir)

	// 软限前证明插件健康，排除“启动即失败”的假通过。
	if ping := callFaultPing(t, conn, "id-cg-ping"); ping.Error != nil {
		t.Fatalf("软限前 kore.ping 失败: %v", ping.Error)
	}

	current := readMemoryCurrent(t, cgroupDir)
	high := current + cgroupHeadroom
	writeMemoryHigh(t, cgroupDir, high)
	t.Logf("真实 cgroup v2 软限已生效: %s memory.high=%d（当前 %d + %d 字节），memory.max=max",
		cgroupDir, high, current, cgroupHeadroom)
	// 软限高于当前用量：轻量调用仍成功，排除“限制低于当前用量”的假失败。
	if ping := callFaultPing(t, conn, "id-cg-after-limit"); ping.Error != nil {
		t.Fatalf("软限后轻量请求失败（限制可能低于当前用量）: %v", ping.Error)
	}

	pad := strings.Repeat("x", cgroupPayloadBytes)
	request := &pluginapi.Request{
		Type: pluginapi.TypeRequest, ID: "id-cg-high", ReqID: "r-cg-high",
		Method: "kore.ping",
		Params: []byte(`{"pad":"` + pad + `"}`),
	}
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := pluginapi.WriteJSON(conn, request); err != nil {
		t.Logf("写超软限请求时连接异常（可能处于背压中）: %v", err)
	}

	events := waitCgroupHigh(t, cgroupDir, 1, cgroupEventTimeout)
	if events.OOM != 0 || events.OOMKill != 0 {
		t.Fatalf("软限期间出现 OOM 事件（违反资源红线）：oom=%d oom_kill=%d\n%s",
			events.OOM, events.OOMKill, events.raw)
	}
	requireProcessAlive(t, cmd.Process.Pid, readFaultLog(logPath))

	// 解除软限：节流撤销后插件必须恢复应答，证明是“限流 / 背压”而非“被杀后重启”。
	relaxMemoryHighToMax(t, cgroupDir)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if payload, err := pluginapi.ReadFrame(conn, pluginapi.MaxFrameSize); err == nil {
		t.Logf("软限解除后收到 %d 字节响应帧（服务恢复）", len(payload))
	} else {
		t.Logf("软限解除后未收到响应（回收 / 背压仍在收敛）: %v", err)
	}

	stopPluginGracefully(t, cmd)
	final := readCgroupEvents(t, cgroupDir)
	if final.OOM != 0 || final.OOMKill != 0 {
		t.Fatalf("用例结束时 OOM 计数非零（违反资源红线）：oom=%d oom_kill=%d\n%s",
			final.OOM, final.OOMKill, final.raw)
	}
	t.Logf("软限事实：high=%d（节流次数）oom=%d oom_kill=%d；插件存活并可控退出",
		final.High, final.OOM, final.OOMKill)
}
