//go:build linux

// 真实 SIGKILL 用例：mysqldump 替身是生产执行路径（dumpDatabase → exec.CommandContext）
// 真实拉起的子进程，测试从外部 kill -9（等价于内核 OOM killer / 运维强杀），断言：
//  1. 生产方法返回可读的 E_UPSTREAM，不是静默成功、不是超时；
//  2. 错误信息带「退出码 -1」——exec.ExitError.ExitCode() 对被信号终止的进程返回 -1，
//     这是生产侧能拿到的「信号死亡」事实；同时保留替身 stderr，证明错误可读；
//  3. 生产 runner 已 Wait 回收该 PID（kill(pid,0)=ESRCH）；
//  4. 失败后不留半成品归档：备份目录只剩 .jobs/ 里的 failed 作业记录。
//
// 门控：默认 `go test` 打印 skip 原因后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// fakeMysqldumpWaitToBeKilled 是 mysqldump 替身：先把「已启动」写到 stderr（生产
// dumpError 会截取 stderr 前 4096 字节），再登记自身 PID，最后 exec sleep 等待外部
// kill -9。PID 文件写在脚本同目录，被杀的就是生产 runner 启动并 Wait 的那个 PID。
const fakeMysqldumpWaitToBeKilled = `#!/bin/sh
echo "替身 mysqldump 已启动，等待 SIGKILL" >&2
printf '%s\n' "$$" > "$(dirname "$0")/runner.pid"
exec sleep 30
`

// TestRealKill9MysqldumpReadableFailure 真实 SIGKILL：生产 backup.create 的 db 维度
// 用替身拉起真实子进程，测试从外部 kill -9 → 可读 E_UPSTREAM + 无半成品残留。
func TestRealKill9MysqldumpReadableFailure(t *testing.T) {
	requireRealFault(t)
	requireBin(t, "sleep", "复现命令 `sh -c 'printf \"%s\\n\" \"$$\" > runner.pid; exec sleep 30'` + `kill -9 <pid>`")

	dir := t.TempDir()
	backupDir := filepath.Join(dir, "backups")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		t.Fatalf("创建备份目录失败：%v", err)
	}
	// 替身脚本放在备份目录之外，避免脚本本身被算进“残留”。
	scriptDir := t.TempDir()
	dump := writeExecutable(t, filepath.Join(scriptDir, "fake-mysqldump.sh"), fakeMysqldumpWaitToBeKilled)
	opts := backupOptions(backupDir, dir, dump)

	out := callBackupAsync("backup.create", dbCreateParams("kore_fault"), opts)
	pid := waitPIDFile(t, filepath.Join(scriptDir, "runner.pid"))

	// 先证真：进程活着才谈得上「被 kill -9 杀死」。
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("runner.pid=%d 在注入前已不存在（%v），pid 文件可能是陈旧值", pid, err)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill -9 真实子进程 pid=%d 失败：%v", pid, err)
	}

	outcome := awaitBackup(t, out)
	// 「退出码 -1」是生产侧对信号死亡的唯一事实：正常退出不会是 -1。
	requireReadableFailure(t, outcome, pluginapi.E_UPSTREAM, "mysqldump", "退出码 -1", "等待 SIGKILL")
	if strings.Contains(outcome.perr.Message, "超时") {
		t.Fatalf("错误落到超时分支，说明子进程不是被 SIGKILL 终止的：%q", outcome.perr.Message)
	}
	requireProcessReaped(t, pid)

	jobErr := requireNoArchiveResidue(t, backupDir)
	if !strings.Contains(jobErr, "mysqldump") {
		t.Fatalf("失败作业记录未点名 mysqldump，可读性不足：%q", jobErr)
	}

	t.Logf("真实 SIGKILL 证据：生产 runner 拉起真实子进程 pid=%d 并 kill -9；"+
		"backup.create 返回 %s（%q）；结果体为空；kill(pid,0)=ESRCH；"+
		"归档零残留（仅 .jobs/ 失败记录：%q）",
		pid, outcome.perr.Code, outcome.perr.Message, jobErr)
}
