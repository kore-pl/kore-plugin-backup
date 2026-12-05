//go:build linux

package fault

// cgroup 软限用例的公共基础设施（各插件仓同构）。
//
// 设计边界（与资源红线一致）：资源红线是目标，不是斩杀线。这里只操作
// memory.high 软限（节流 / 背压 / 回收）；memory.max 与 memory.swap.max
// 显式钉在 max，内核没有可执行的斩杀线。
//
// cgroup 选择：在当前进程所属 cgroup 的可写祖先上直接建委派子树目录（不经过
// systemd-run scope），因此不会产生 Result=oom-kill 的 systemd 单元，也不会
// 触发「设备内存接近占满」通知。环境不具备委派子树时显式 Skip，不伪造结果。

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

var faultCgroupSeq atomic.Uint64

// createFaultCgroup 在当前进程所属 cgroup 的可写祖先上创建委派子树，返回其目录。
// 选择标准：cgroup v2、祖先已把 memory 控制器交给子树（subtree_control 含 memory）、
// 且当前用户可创建子目录。逐级向上找，找不到就 skip——不伪造 cgroup 结果。
func createFaultCgroup(t *testing.T, kind string) string {
	t.Helper()
	dir := filepath.Join("/sys/fs/cgroup", selfCgroupPath(t))
	for {
		if memoryDelegated(dir) {
			name := fmt.Sprintf("kore-fault-%s-%d-%d", kind, os.Getpid(), faultCgroupSeq.Add(1))
			candidate := filepath.Join(dir, name)
			if err := os.Mkdir(candidate, 0o755); err == nil {
				if err := prepareSoftLimit(candidate); err == nil {
					t.Cleanup(func() { cleanupFaultCgroup(candidate) })
					return candidate
				}
				_ = os.Remove(candidate)
			}
		}
		if dir == "/sys/fs/cgroup" {
			break
		}
		dir = filepath.Dir(dir)
	}
	t.Skip("未找到可写且已委派 memory 控制器的祖先 cgroup（需要 cgroup v2 + systemd Delegate），跳过真实软限用例")
	return ""
}

// selfCgroupPath 返回当前进程的 cgroup v2 相对路径（不带前导斜杠）。
func selfCgroupPath(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Skipf("读取 /proc/self/cgroup 失败（%v），跳过真实软限用例", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if path, ok := strings.CutPrefix(line, "0::"); ok {
			return strings.TrimPrefix(path, "/")
		}
	}
	t.Skip("当前进程不在 cgroup v2 统一层级，跳过真实软限用例")
	return ""
}

// memoryDelegated 判断 dir 是否已把 memory 控制器委派给子树。
func memoryDelegated(dir string) bool {
	controllers, err := os.ReadFile(filepath.Join(dir, "cgroup.controllers"))
	if err != nil || !cgroupWord(controllers, "memory") {
		return false
	}
	subtree, err := os.ReadFile(filepath.Join(dir, "cgroup.subtree_control"))
	return err == nil && cgroupWord(subtree, "memory")
}

// cgroupWord 判断 cgroup 控制文件里是否含指定控制项。
func cgroupWord(data []byte, want string) bool {
	for _, field := range strings.Fields(string(data)) {
		if field == want {
			return true
		}
	}
	return false
}

// prepareSoftLimit 校验叶子 cgroup 具备软限文件，并把硬限钉在 max。
// 任一步失败都返回错误，由调用方换祖先或最终 Skip——绝不在没有“无硬限”保证时继续。
func prepareSoftLimit(dir string) error {
	for _, file := range []string{"memory.high", "memory.events", "memory.max", "cgroup.procs"} {
		if _, err := os.Stat(filepath.Join(dir, file)); err != nil {
			return err
		}
	}
	// 红线：绝不设置硬限。memory.max / memory.swap.max 显式保持 max，内核无从杀进程。
	for _, file := range []string{"memory.max", "memory.swap.max"} {
		path := filepath.Join(dir, file)
		if _, err := os.Stat(path); err != nil {
			continue
		}
		if err := os.WriteFile(path, []byte("max"), 0); err != nil {
			return fmt.Errorf("写 %s=max 失败: %w", file, err)
		}
		got, err := os.ReadFile(path)
		if err != nil || strings.TrimSpace(string(got)) != "max" {
			return fmt.Errorf("%s 未保持 max（got=%q err=%v）", file, strings.TrimSpace(string(got)), err)
		}
	}
	return nil
}

// movePidInto 把进程移入委派子树，并回读确认落点。
func movePidInto(t *testing.T, dir string, pid int) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte(strconv.Itoa(pid)), 0); err != nil {
		t.Fatalf("把 pid %d 移入 %s 失败: %v", pid, dir, err)
	}
	for _, got := range cgroupPids(dir) {
		if got == pid {
			return
		}
	}
	t.Fatalf("pid %d 未出现在 %s/cgroup.procs（移入未生效）", pid, dir)
}

// cgroupPids 读取子树内的进程 PID 列表。
func cgroupPids(dir string) []int {
	data, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	if err != nil {
		return nil
	}
	pids := make([]int, 0, 4)
	for _, field := range strings.Fields(string(data)) {
		if pid, err := strconv.Atoi(field); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids
}

// readMemoryCurrent 读取子树当前内存用量（字节）。
func readMemoryCurrent(t *testing.T, dir string) int64 {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "memory.current"))
	if err != nil {
		t.Fatalf("读 memory.current 失败: %v", err)
	}
	current, parseErr := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if parseErr != nil {
		t.Fatalf("解析 memory.current=%q 失败: %v", raw, parseErr)
	}
	return current
}

// writeMemoryHigh 写入软限；回读确认生效。
func writeMemoryHigh(t *testing.T, dir string, value int64) {
	t.Helper()
	want := strconv.FormatInt(value, 10)
	if err := os.WriteFile(filepath.Join(dir, "memory.high"), []byte(want), 0); err != nil {
		t.Fatalf("写 memory.high=%s 失败: %v", want, err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "memory.high"))
	if err != nil || strings.TrimSpace(string(got)) != want {
		t.Fatalf("memory.high 未生效: got=%q want=%s err=%v", strings.TrimSpace(string(got)), want, err)
	}
}

// relaxMemoryHighToMax 撤销软限（置 max），让被节流的分配继续推进。
func relaxMemoryHighToMax(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "memory.high"), []byte("max"), 0); err != nil {
		t.Fatalf("写 memory.high=max 失败: %v", err)
	}
}

// cgroupEvents 是 memory.events 里本用例关心的计数。
type cgroupEvents struct {
	Low     int64
	High    int64
	Max     int64
	OOM     int64
	OOMKill int64
	raw     string
}

// readCgroupEvents 解析 memory.events。
func readCgroupEvents(t *testing.T, dir string) cgroupEvents {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "memory.events"))
	if err != nil {
		t.Fatalf("读 memory.events 失败: %v", err)
	}
	events := cgroupEvents{raw: string(data)}
	for _, line := range strings.Split(events.raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		value, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "low":
			events.Low = value
		case "high":
			events.High = value
		case "max":
			events.Max = value
		case "oom":
			events.OOM = value
		case "oom_kill":
			events.OOMKill = value
		}
	}
	return events
}

// waitCgroupHigh 轮询等待 memory.events.high 达到阈值；超时即失败并打印原始计数。
func waitCgroupHigh(t *testing.T, dir string, want int64, timeout time.Duration) cgroupEvents {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		events := readCgroupEvents(t, dir)
		if events.High >= want {
			return events
		}
		if time.Now().After(deadline) {
			current, _ := os.ReadFile(filepath.Join(dir, "memory.current"))
			high, _ := os.ReadFile(filepath.Join(dir, "memory.high"))
			t.Fatalf("等待 memory.events high≥%d 超时（%s）：current=%q high=%q\n%s",
				want, timeout, strings.TrimSpace(string(current)), strings.TrimSpace(string(high)), events.raw)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// requireProcessAlive 断言进程仍存活（软限不得演变成被动斩杀）。
func requireProcessAlive(t *testing.T, pid int, logs string) {
	t.Helper()
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("插件 pid=%d 在软限触发后已不存在（%v）：被动被杀，违反资源红线；stderr=%s",
			pid, err, logs)
	}
}

// stopPluginGracefully 用 SIGTERM 让插件可控退出；超时才以 SIGKILL 收尾（仅本测试进程）。
func stopPluginGracefully(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if cmd.Process == nil || cmd.ProcessState != nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Logf("插件 5s 内未在 SIGTERM 后退出（软限节流中），以 SIGKILL 收尾")
		_ = cmd.Process.Kill()
		<-done
	}
}

// cleanupFaultCgroup 只收尾本用例自己创建的子树：先 SIGTERM，再 cgroup.kill 兜底，最后 rmdir。
func cleanupFaultCgroup(dir string) {
	if pids := cgroupPids(dir); len(pids) > 0 {
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGTERM)
		}
		if !waitCgroupEmpty(dir, 2*time.Second) {
			_ = os.WriteFile(filepath.Join(dir, "cgroup.kill"), []byte("1"), 0)
			_ = waitCgroupEmpty(dir, 2*time.Second)
		}
	}
	for i := 0; i < 10; i++ {
		if os.Remove(dir) == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitCgroupEmpty 在预算内等待子树无进程。
func waitCgroupEmpty(dir string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if len(cgroupPids(dir)) == 0 {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}
