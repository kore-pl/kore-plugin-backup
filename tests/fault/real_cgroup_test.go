//go:build linux

// 真实 cgroup OOM 用例：生产 backup.create 的 db 维度通过 systemd 用户会话的瞬时
// scope 拉起 mysqldump 替身，scope 上施加 MemoryMax=32M + MemorySwapMax=0 +
// OOMPolicy=continue；替身在 scope 内分配并触碰 128 MiB 匿名内存，内核 OOM killer
// 以 SIGKILL 终止它。断言：
//  1. 生产方法返回可读的 E_UPSTREAM（不是静默成功、不是超时）；
//  2. 内核事实可查：scope 的 memory.max=32M、memory.swap.max=0、memory.events
//     oom_kill≥1、被终止的子进程退出状态 137（128+SIGKILL）；
//  3. 瞬时 scope 无残留（单元 not-found、cgroup 目录消失）；备份失败不留半成品归档。
//
// OOMPolicy=continue 是必须的：systemd 在 scope 发生 OOM 后默认会把单元置为 failed
// 并向剩余进程发 SIGTERM，continue 让单元留在运行态，替身才能把 memory.events 与
// 子进程退出状态落盘。
//
// 依赖 systemd 用户管理器（systemd-run --user）与 python3（内存分配器）；环境不具备时
// skip 并打印复现命令与原文——skip 不是通过，真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-backup/internal/backupop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realCgroupMemoryMax 是瞬时 scope 的内存上限（与任务口径一致）。
	realCgroupMemoryMax = "32M"
	// realCgroupMemoryBytes 是 32M 的字节数，用于核对 scope 内 memory.max 实际生效值。
	realCgroupMemoryBytes = 32 << 20
	// realCgroupHogBytes 是替身触碰的匿名内存：远大于 32M 限额，保证触发内核 OOM。
	realCgroupHogBytes = 128 << 20
	// realCgroupKilledStatus 是 shell 观察到的「子进程被 SIGKILL 终止」退出状态（128+9）。
	realCgroupKilledStatus = 137
	// realCgroupSettleBudget 是等待瞬时 scope 回收的上限。
	realCgroupSettleBudget = 5 * time.Second
)

// cgroupSupport 是 cgroup 用例依赖的两个用户态命令绝对路径。
type cgroupSupport struct {
	systemdRun string
	systemctl  string
}

// cgroupEvidence 是替身在 scope 内写下的取证：全部来自 /proc 与 /sys/fs/cgroup。
type cgroupEvidence struct {
	unit          string
	cgroup        string
	pid           int
	memoryMax     string
	memorySwapMax string
	hogPID        int
	hogStatus     int
	oom           int
	oomKill       int
	raw           string
}

// requireCgroupSupport 做真实注入前的环境探测：门控、命令、用户会话变量、cgroup v2，
// 并在一个一次性 scope 上核对 MemoryMax=32M / MemorySwapMax=0 确实生效。
// 任何一项不满足都 skip 并打印原因与复现命令，不把环境缺失伪装成通过。
func requireCgroupSupport(t *testing.T) cgroupSupport {
	t.Helper()
	requireRealFault(t)
	support := cgroupSupport{
		systemdRun: requireBin(t, "systemd-run",
			"复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- python3 -c 'a=b\"x\"*(128<<20)'`"),
		systemctl: requireBin(t, "systemctl",
			"复现命令 `systemctl --user show <unit>.scope -p LoadState`"),
	}
	requireBin(t, "python3", "复现命令 `python3 -c 'a=b\"x\"*(128<<20)'`")

	xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR"))
	dbus := strings.TrimSpace(os.Getenv("DBUS_SESSION_BUS_ADDRESS"))
	if xdg == "" || dbus == "" {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：缺少 systemd 用户会话变量（XDG_RUNTIME_DIR=%q，DBUS_SESSION_BUS_ADDRESS=%q）；复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- true`",
			xdg, dbus))
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs("/sys/fs/cgroup", &stat); err != nil || stat.Type != 0x63677270 {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：/sys/fs/cgroup 不是 cgroup v2（err=%v，type=%#x）；本用例依赖 cgroup v2 的 memory.max 与 memory.events",
			err, stat.Type))
	}

	// 预检：用户管理器可达，且 scope 上两个内存属性真的落进 cgroup。
	probeUnit := realCgroupUnitName("probe")
	probe := `cgroup_path=$(sed -n 's/^0:://p' /proc/self/cgroup); cat "/sys/fs/cgroup$cgroup_path/memory.max"`
	out, err := exec.Command(support.systemdRun, "--user", "--quiet", "--collect", "--scope",
		"--unit="+probeUnit, "-p", "MemoryMax="+realCgroupMemoryMax, "-p", "MemorySwapMax=0",
		"-p", "OOMPolicy=continue",
		"--", "sh", "-c", probe).CombinedOutput()
	if err != nil {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：systemd-run --user --scope 预检失败（退出 %v；原文：%s）；复现命令 `systemd-run --user --scope -p MemoryMax=32M -p MemorySwapMax=0 -- sh -c 'cat /sys/fs/cgroup$(sed -n \"s/^0:://p\" /proc/self/cgroup)/memory.max'`",
			err, lastLine(string(out))))
	}
	if got := strings.TrimSpace(string(out)); got != strconv.Itoa(realCgroupMemoryBytes) {
		skipRealFault(t, fmt.Sprintf(
			"不可用环境：瞬时 scope 的 memory.max=%q，期望 %d（限额未生效）；原文：%s",
			got, realCgroupMemoryBytes, lastLine(string(out))))
	}
	return support
}

// realCgroupUnitName 生成唯一的瞬时 scope 名（scope 结束后 systemd 自动卸载）。
func realCgroupUnitName(kind string) string {
	return fmt.Sprintf("kore-fault-backup-%s-%d-%d", kind, os.Getpid(), time.Now().UnixNano())
}

// writeCgroupWrapper 把 systemd-run 包成 mysqldump 替身入口：生产执行路径只认一个
// 可执行路径，wrapper 负责把执行环境带进 systemd-run（生产子进程环境是白名单，
// XDG/DBUS 不会自动透传）。
func writeCgroupWrapper(t *testing.T, dir, name, unit, standIn string, support cgroupSupport) string {
	t.Helper()
	body := fmt.Sprintf(`#!/bin/sh
export XDG_RUNTIME_DIR='%s'
export DBUS_SESSION_BUS_ADDRESS='%s'
exec '%s' --user --quiet --collect --scope --unit=%s -p MemoryMax=%s -p MemorySwapMax=0 -p OOMPolicy=continue -- '%s'
`, os.Getenv("XDG_RUNTIME_DIR"), os.Getenv("DBUS_SESSION_BUS_ADDRESS"),
		support.systemdRun, unit, realCgroupMemoryMax, standIn)
	return writeExecutable(t, filepath.Join(dir, name), body)
}

// writeCgroupStandIn 写出被 OOM 的 mysqldump 替身：先记录自身 cgroup 与限额
// （证明它在 scope 内），再起 python3 触碰 128 MiB 触发内核 OOM，最后把子进程退出
// 状态与 memory.events 落盘，并以该状态退出——生产执行路径看到的必须是一次失败。
func writeCgroupStandIn(t *testing.T, dir, name, unit, evidence string) string {
	t.Helper()
	body := fmt.Sprintf(`#!/bin/sh
cgroup_path=$(sed -n 's/^0:://p' /proc/self/cgroup)
memory_max=$(cat "/sys/fs/cgroup$cgroup_path/memory.max" 2>/dev/null)
memory_swap_max=$(cat "/sys/fs/cgroup$cgroup_path/memory.swap.max" 2>/dev/null)
{
  echo "unit=%s"
  echo "cgroup=$cgroup_path"
  echo "pid=$$"
  echo "memory.max=$memory_max"
  echo "memory.swap.max=$memory_swap_max"
} >> '%s'
python3 -c 'a = b"x" * %d' &
hog_pid=$!
echo "hog_pid=$hog_pid" >> '%s'
wait "$hog_pid"
hog_status=$?
{
  echo "hog_status=$hog_status"
  while IFS= read -r evline; do printf '%%s\n' "$evline"; done < "/sys/fs/cgroup$cgroup_path/memory.events" 2>/dev/null
} >> '%s'
exit "$hog_status"
`, unit, evidence, realCgroupHogBytes, evidence, evidence)
	return writeExecutable(t, filepath.Join(dir, name), body)
}

// readCgroupEvidence 解析替身落盘的取证文件；缺字段保留零值，由断言报出。
func readCgroupEvidence(t *testing.T, path string) cgroupEvidence {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 cgroup 取证文件失败（替身未在 scope 内启动？）：%v", err)
	}
	evidence := cgroupEvidence{raw: string(data)}
	for _, line := range strings.Split(evidence.raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if key, value, ok := strings.Cut(line, "="); ok {
			switch key {
			case "unit":
				evidence.unit = value
			case "cgroup":
				evidence.cgroup = value
			case "pid":
				evidence.pid = atoiOrZero(value)
			case "memory.max":
				evidence.memoryMax = value
			case "memory.swap.max":
				evidence.memorySwapMax = value
			case "hog_pid":
				evidence.hogPID = atoiOrZero(value)
			case "hog_status":
				evidence.hogStatus = atoiOrZero(value)
			}
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		switch fields[0] {
		case "oom":
			evidence.oom = atoiOrZero(fields[1])
		case "oom_kill":
			evidence.oomKill = atoiOrZero(fields[1])
		}
	}
	return evidence
}

// atoiOrZero 解析失败时返回 0，让断言给出原始取证而不是解析崩溃。
func atoiOrZero(raw string) int {
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0
	}
	return value
}

// assertCgroupOOM 断言内核事实，而不是只看 Go 侧错误文案：
// scope 限额生效、子进程确实被 SIGKILL、memory.events 记录了 OOM、生产 runner 已回收进程。
func assertCgroupOOM(t *testing.T, evidence cgroupEvidence, unit string) {
	t.Helper()
	if evidence.unit != unit {
		t.Fatalf("取证 unit=%q，期望 %q（替身跑在了别的 scope）；取证：\n%s", evidence.unit, unit, evidence.raw)
	}
	if !strings.Contains(evidence.cgroup, unit) {
		t.Fatalf("替身 cgroup=%q 不含 unit %q（不在目标 scope 内）；取证：\n%s", evidence.cgroup, unit, evidence.raw)
	}
	if want := strconv.Itoa(realCgroupMemoryBytes); evidence.memoryMax != want {
		t.Fatalf("scope 内 memory.max=%q，期望 %q（限额未生效，OOM 断言不成立）；取证：\n%s",
			evidence.memoryMax, want, evidence.raw)
	}
	if evidence.memorySwapMax != "0" {
		t.Fatalf("scope 内 memory.swap.max=%q，期望 \"0\"（swap 未禁用时匿名内存被换出，不会 OOM）；取证：\n%s",
			evidence.memorySwapMax, evidence.raw)
	}
	if evidence.pid <= 0 || evidence.hogPID <= 0 {
		t.Fatalf("取证缺少有效 pid（pid=%d，hog_pid=%d）；取证：\n%s", evidence.pid, evidence.hogPID, evidence.raw)
	}
	if evidence.hogStatus != realCgroupKilledStatus {
		t.Fatalf("scope 内被终止的子进程退出状态=%d，期望 %d（128+SIGKILL=9）；取证：\n%s",
			evidence.hogStatus, realCgroupKilledStatus, evidence.raw)
	}
	if evidence.oom < 1 || evidence.oomKill < 1 {
		t.Fatalf("memory.events oom=%d oom_kill=%d，期望均 ≥1（内核 OOM 未发生）；取证：\n%s",
			evidence.oom, evidence.oomKill, evidence.raw)
	}
	if err := syscall.Kill(evidence.pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("scope 主进程 pid=%d 未被回收（kill(pid,0)=%v，期望 ESRCH）", evidence.pid, err)
	}
}

// assertCgroupScopeGone 断言瞬时 scope 无残留：单元 LoadState=not-found、不在
// list-units --all 里、cgroup 目录已消失；三者任一不满足都算残留。
func assertCgroupScopeGone(t *testing.T, systemctl, unit, cgroupPath string) {
	t.Helper()
	deadline := time.Now().Add(realCgroupSettleBudget)
	var (
		loadState  string
		cgroupStat string
	)
	for {
		loadState = systemctlValue(t, systemctl, unit+".scope", "LoadState")
		_, statErr := os.Stat("/sys/fs/cgroup" + cgroupPath)
		cgroupStat = fmt.Sprint(statErr)
		if loadState == "not-found" && errors.Is(statErr, os.ErrNotExist) {
			out, err := exec.Command(systemctl, "--user", "--no-pager", "--no-legend",
				"list-units", "--all", "--type=scope").CombinedOutput()
			if err != nil {
				t.Fatalf("枚举用户 scope 失败：%v（原文：%s）", err, lastLine(string(out)))
			}
			if !strings.Contains(string(out), unit) {
				return
			}
			loadState = "listed"
		}
		if time.Now().After(deadline) {
			t.Fatalf("瞬时 scope 残留：%s.scope LoadState=%s，cgroup 目录 %s stat=%s（期望 not-found 且目录不存在）",
				unit, loadState, "/sys/fs/cgroup"+cgroupPath, cgroupStat)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// systemctlValue 读取 systemd 单元属性（单元不存在时返回 not-found，不报错）。
func systemctlValue(t *testing.T, systemctl, unit, property string) string {
	t.Helper()
	out, err := exec.Command(systemctl, "--user", "show", unit,
		"--property", property, "--value").Output()
	if err != nil {
		t.Fatalf("systemctl --user show %s --property %s 失败：%v", unit, property, err)
	}
	return strings.TrimSpace(string(out))
}

// resetFailedScope 是失败路径的兜底清理：--collect 正常会卸载单元，
// 这里只处理断言中途失败等异常路径，避免给宿主留下 failed 记录。
func resetFailedScope(t *testing.T, systemctl, unit string) {
	t.Helper()
	_ = exec.Command(systemctl, "--user", "reset-failed", unit+".scope").Run()
}

// TestRealCgroupOOMMysqldumpReadableFailure 真实 cgroup OOM（备份路径）：
// mysqldump 替身在生产执行路径拉起的瞬时 scope 内被内核 OOM 杀死 →
// backup.create 必须返回可读的 E_UPSTREAM，且失败路径删除半成品、备份目录零残留。
func TestRealCgroupOOMMysqldumpReadableFailure(t *testing.T) {
	support := requireCgroupSupport(t)
	dir := t.TempDir()
	backupDir := filepath.Join(dir, "backups")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		t.Fatalf("创建备份目录失败：%v", err)
	}
	unit := realCgroupUnitName("dump")
	evidencePath := filepath.Join(dir, "evidence-oom.txt")
	standIn := writeCgroupStandIn(t, dir, "fake-mysqldump-oom.sh", unit, evidencePath)
	wrapper := writeCgroupWrapper(t, dir, "mysqldump-cgroup-wrapper.sh", unit, standIn, support)
	t.Cleanup(func() { resetFailedScope(t, support.systemctl, unit) })

	opts := backupOptions(backupDir, dir, wrapper)
	raw, perr := backupop.Call("backup.create",
		json.RawMessage(dbCreateParams("kore_fault")), opts, nil)
	outcome := backupOutcome{raw: raw, perr: perr}

	requireReadableFailure(t, outcome, pluginapi.E_UPSTREAM, "mysqldump", "退出码 137", "Killed")
	if strings.Contains(outcome.perr.Message, "超时") {
		t.Fatalf("cgroup OOM 落到超时分支（内核 OOM 应当立即返回）：%q", outcome.perr.Message)
	}

	// 失败不留半成品：归档/staging/sidecar 全部清理，只剩 .jobs/ 失败记录。
	jobErr := requireNoArchiveResidue(t, backupDir)
	if !strings.Contains(jobErr, "mysqldump") {
		t.Fatalf("失败作业记录未点名 mysqldump，可读性不足：%q", jobErr)
	}

	evidence := readCgroupEvidence(t, evidencePath)
	assertCgroupOOM(t, evidence, unit)
	assertCgroupScopeGone(t, support.systemctl, unit, evidence.cgroup)

	t.Logf("真实 cgroup OOM 证据（mysqldump）：scope=%s memory.max=%s memory.swap.max=%s；"+
		"hog pid=%d 被 SIGKILL（退出状态 %d，memory.events oom=%d oom_kill=%d）；"+
		"backup.create 返回 %s（%q）；归档零残留（仅 .jobs/ 失败记录：%q）；scope 无残留",
		evidence.cgroup, evidence.memoryMax, evidence.memorySwapMax,
		evidence.hogPID, evidence.hogStatus, evidence.oom, evidence.oomKill,
		perr.Code, perr.Message, jobErr)
}
