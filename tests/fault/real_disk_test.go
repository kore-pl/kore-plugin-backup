//go:build linux

// 真实 ENOSPC 用例：备份目录是 64 KiB tmpfs，生产 backup.create 的 site 维度把
// 512 KiB 不可压缩内容真实写进归档 → 内核返回 ENOSPC。断言：
//  1. 控制组：同一 tmpfs 上直接写 512 KiB 必须得到 syscall.ENOSPC（证明限额生效）；
//  2. 生产方法返回可读的 E_INTERNAL，message 含内核 errno 原文 "no space left on device"；
//  3. 失败后不留半成品：归档文件、staging 目录、sidecar 全部删除，只剩 .jobs/ 的
//     failed 作业记录（设计内的可观测性落盘）。
//
// 挂 64 KiB tmpfs 需要 CAP_SYS_ADMIN，因此父用例用 `unshare -rm` 复跑本测试二进制、
// 只执行子用例；父进程只做环境探测与结论转述，子进程里的断言全是硬失败（不 skip），
// 避免「子进程 skip、父进程 exit 0」的假通过。
package fault

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/pengtang1024/kore-plugin-backup/internal/backupop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realENOSPCChildEnv 把「已在 user+mount 命名空间内」传达给复用的测试二进制：
	// 值为挂了 64 KiB tmpfs 的备份目录。
	realENOSPCChildEnv = "KORE_REAL_BACKUP_ENOSPC_DIR"

	// realENOSPCChildCase 是子用例过滤表达式：父进程复跑同一二进制时只跑它。
	realENOSPCChildCase = "^TestRealENOSPCNoHalfWrite$"

	// realENOSPCTmpfsSize 是 tmpfs 容量：放得下目录项与启动期写入，
	// 远小于一次归档输出（512 KiB）。
	realENOSPCTmpfsSize = "64k"

	// realENOSPCFloodBytes 是控制组与源数据的字节数（512 KiB ≫ 64 KiB 限额）。
	realENOSPCFloodBytes = 512 << 10
)

// TestRealENOSPCNoHalfWrite 真实 ENOSPC（方法级）：备份目录是 64 KiB tmpfs，
// 生产 backup.create 的真实 tar+gzip 写入把文件系统写满 → 内核 ENOSPC →
// 可读错误 + 无半成品残留。
func TestRealENOSPCNoHalfWrite(t *testing.T) {
	requireRealFault(t)
	if backupDir := os.Getenv(realENOSPCChildEnv); backupDir != "" {
		requireENOSPCCreate(t, backupDir)
		return
	}

	unshare := requireBin(t, "unshare", "复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=64k tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=512'`")
	sh := requireBin(t, "sh", "复现命令 `sh -c 'dd if=/dev/zero of=/dev/full bs=1024 count=1'`")
	binary, err := os.Executable()
	if err != nil {
		t.Fatalf("定位测试二进制失败：%v", err)
	}
	dir := t.TempDir()

	// 环境探测：同一命名空间里挂 64 KiB tmpfs 并写 512 KiB，必须拿到内核 ENOSPC。
	// 不具备 user namespace / tmpfs 限额的宿主在这里 skip，并打印可复现命令与原文。
	probe := `mount -t tmpfs -o size=` + realENOSPCTmpfsSize + ` tmpfs "$1" || exit 97
dd if=/dev/zero of="$1/probe.bin" bs=1024 count=512
status=$?
rm -f "$1/probe.bin"
exit $status`
	probeOut, probeErr := exec.Command(unshare, "-rm", sh, "-c", probe, "sh", dir).CombinedOutput()
	if probeErr == nil || !strings.Contains(string(probeOut), "No space left on device") {
		skipRealFault(t, "不可用环境：user+mount 命名空间或 tmpfs 限额不可用（退出："+
			errText(probeErr)+"；原文："+lastLine(string(probeOut))+"）；复现命令 `unshare -rm sh -c 'mount -t tmpfs -o size=64k tmpfs <dir> && dd if=/dev/zero of=<dir>/x bs=1024 count=512'`")
	}

	// 子用例：同一二进制在新命名空间内只跑本用例，断言落在生产备份路径上。
	child := `mount -t tmpfs -o size=` + realENOSPCTmpfsSize + ` tmpfs "$1" || exit 97
exec "$2" -test.run="$3" -test.v -test.timeout=120s`
	cmd := exec.Command(unshare, "-rm", sh, "-c", child, "sh", dir, binary, realENOSPCChildCase)
	cmd.Env = append(os.Environ(), realFaultGate+"=1", realENOSPCChildEnv+"="+dir)
	childOut, childErr := cmd.CombinedOutput()
	if childErr != nil {
		t.Fatalf("真实 ENOSPC 子用例失败（退出 %v）：\n%s", childErr, childOut)
	}
	if !strings.Contains(string(childOut), "真实 ENOSPC 证据") {
		t.Fatalf("子用例退出 0 但没有 ENOSPC 证据标记（skip 不等于通过）：\n%s", childOut)
	}
	for _, line := range strings.Split(string(childOut), "\n") {
		if strings.Contains(line, "真实 ENOSPC 证据") {
			t.Logf("子用例证据：%s", strings.TrimSpace(line))
		}
	}
	t.Logf("真实 ENOSPC 父进程核对：子用例在 unshare -rm 命名空间内 exit 0 且带证据标记；末行：%s",
		lastLine(string(childOut)))
}

// requireENOSPCCreate 是命名空间内的子用例：在已挂 64 KiB tmpfs 的备份目录上走
// 生产 backup.create 真实归档路径，断言内核 ENOSPC 被读成可读错误且无半写。
func requireENOSPCCreate(t *testing.T, backupDir string) {
	t.Helper()

	// 证据 0：目录容量确实是 64 KiB（tmpfs 限额已生效，不是普通目录）。
	var stat syscall.Statfs_t
	if err := syscall.Statfs(backupDir, &stat); err != nil {
		t.Fatalf("statfs %s 失败：%v", backupDir, err)
	}
	totalBytes := stat.Blocks * uint64(stat.Bsize)
	if totalBytes == 0 || totalBytes > 128<<10 {
		t.Fatalf("备份目录容量 = %d 字节，期望 ≤128 KiB 的 tmpfs 限额（限额未生效）", totalBytes)
	}

	// 证据 1：控制组——内核对本目录的 512 KiB 写入真的返回 ENOSPC。
	probePath := filepath.Join(backupDir, "kernel-probe.bin")
	writeErr := os.WriteFile(probePath, make([]byte, realENOSPCFloodBytes), 0o600)
	_ = os.Remove(probePath)
	if !errors.Is(writeErr, syscall.ENOSPC) {
		t.Fatalf("控制组：写 %d 字节未返回 ENOSPC，而是 %v", realENOSPCFloodBytes, writeErr)
	}

	// 证据 2：生产归档路径。源数据在 tmpfs 之外，内容用 crypto/rand 生成（不可压缩，
	// 保证 gzip 后仍超过 64 KiB 限额），由生产 realFS 真实写 tar+gzip。
	workspace := t.TempDir()
	source := filepath.Join(workspace, "src")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatalf("创建源目录失败：%v", err)
	}
	payload := make([]byte, realENOSPCFloodBytes)
	if _, err := rand.Read(payload); err != nil {
		t.Fatalf("生成不可压缩源数据失败：%v", err)
	}
	if err := os.WriteFile(filepath.Join(source, "payload.bin"), payload, 0o644); err != nil {
		t.Fatalf("写源数据失败：%v", err)
	}

	raw, perr := backupop.Call("backup.create",
		json.RawMessage(siteCreateParams(source)), backupOptions(backupDir, workspace, ""), nil)
	outcome := backupOutcome{raw: raw, perr: perr}
	requireReadableFailure(t, outcome, pluginapi.E_INTERNAL)
	if !strings.Contains(strings.ToLower(outcome.perr.Message), "no space left on device") {
		t.Fatalf("错误信息未含内核 ENOSPC 原文（应至少出现 no space left on device）：%q", outcome.perr.Message)
	}
	if strings.Contains(outcome.perr.Message, "超时") {
		t.Fatalf("ENOSPC 场景落到超时分支（写失败应当立即返回）：%q", outcome.perr.Message)
	}

	// 证据 3：无半写——归档、staging、sidecar 全部清理，只剩 .jobs/ 失败记录。
	jobErr := requireNoArchiveResidue(t, backupDir)
	if !strings.Contains(strings.ToLower(jobErr), "no space left on device") {
		t.Fatalf("失败作业记录未含 ENOSPC 原文，可读性不足：%q", jobErr)
	}

	t.Logf("真实 ENOSPC 证据：tmpfs 容量 %d 字节；控制组 %d 字节写入 → ENOSPC；"+
		"backup.create 返回 %s（%q）；归档/staging/sidecar 零残留；失败作业记录=%q",
		totalBytes, realENOSPCFloodBytes, perr.Code, perr.Message, jobErr)
}

// errText 把 error 压成一行，nil 时返回 "nil"（skip 证据不丢）。
func errText(err error) string {
	if err == nil {
		return "nil"
	}
	return strings.Join(strings.Fields(err.Error()), " ")
}
