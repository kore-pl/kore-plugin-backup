//go:build linux

// 真实超时用例（task-153）：mysqldump 替身是生产 dumpDatabase → exec.CommandContext
// 真实拉起的子进程（exec sleep 5）；超时预算取备份生产契约允许的最小值
// （backupop.ScheduleMinTimeoutS = 1s，与内核 scheduler timeout_s 下限、协议
// MinTimeoutMS=1000 同口径）。
//
// 生产 dumpDatabase 的硬超时 dbDumpTimeout 是 30 分钟常量（与 ScheduleDefaultTimeoutS
// 对齐），直接等 30 分钟不可行；本用例用 `go test -overlay` 只在**测试构建**里把该
// 常量覆盖为最小预算，仓库文件不动、断言不放宽：
//  1. 1s 到点后 os/exec 终止真实子进程，生产 Wait 回收（kill(pid,0)=ESRCH）；
//  2. backup.create 返回 E_UPSTREAM「mysqldump 超过 1s 未完成，已终止」，
//     是超时分支而不是「退出码」/「启动失败」分支，也不是静默成功；
//  3. 失败只留 .jobs/ 的 failed 记录，归档/staging/sidecar 零半成品。
//
// 门控：默认 `go test` 打印 skip 原因后跳过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-backup/internal/backupop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realTimeoutChildEnv 标记「当前进程是父用例用 -overlay 最小预算拉起的子进程」。
	// 只有父用例设置它，避免父/子用例互相递归。
	realTimeoutChildEnv = "KORE_BACKUP_REAL_TIMEOUT_CHILD"

	// realTimeoutMinBudget 是备份生产契约允许的最小超时预算（整秒下限 1s）。
	// 生产 dumpDatabase 的硬超时是 30 分钟常量，本用例仅在测试构建里覆盖为该值。
	realTimeoutMinBudget = time.Duration(backupop.ScheduleMinTimeoutS) * time.Second

	// realTimeoutSleep 是替身自然退出的时长；超时必须远早于它发生。
	realTimeoutSleep = 5 * time.Second

	// realTimeoutElapsedLimit 是「预算已生效」的耗时上界（1s 预算 + 进程启动余量，
	// 远小于替身 5s 自然退出）。
	realTimeoutElapsedLimit = 4 * time.Second
)

// fakeMysqldumpSleepThroughBudget 是 mysqldump 替身：先登记自身 PID（证明生产 runner
// 真的拉起了真实子进程），再 exec sleep 5 等待 1s 生产预算到点把它杀掉。exec 保证
// 被终止的 PID 就是生产 runner 启动并 Wait 回收的那个 PID，而不是孙进程。
const fakeMysqldumpSleepThroughBudget = `#!/bin/sh
echo "替身 mysqldump 已启动，等待生产最小超时预算" >&2
printf '%s\n' "$$" > "$(dirname "$0")/runner.pid"
exec sleep 5
`

// dbDumpTimeoutLine 匹配生产硬超时常量赋值行（只用于测试构建的预算覆盖）。
var dbDumpTimeoutLine = regexp.MustCompile(`(?m)^([ \t]*dbDumpTimeout = )[^\n]+$`)

// TestRealTimeoutMysqldumpMinimalBudget 是真实超时的父用例：把生产超时常量在测试
// 构建里覆盖为最小预算，再拉起子进程跑生产 backup.create，断言超时/回收/零残留。
func TestRealTimeoutMysqldumpMinimalBudget(t *testing.T) {
	requireRealFault(t)
	if os.Getenv(realTimeoutChildEnv) == "1" {
		skipRealFault(t, "当前进程是父用例拉起的 -overlay 最小预算子进程，父用例负责断言")
	}
	goBin := requireBin(t, "go", "复现命令：用 -overlay 把 internal/backupop/dbdump.go 的 "+
		"dbDumpTimeout 覆盖为 1s 后，`KORE_REAL_FAULT=1 KORE_BACKUP_REAL_TIMEOUT_CHILD=1 "+
		"go test -run '^TestRealTimeoutMysqldumpMinimalBudgetChild$' ./tests/fault/`")

	packageDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("读取测试工作目录失败：%v", err)
	}
	repoRoot := filepath.Dir(filepath.Dir(packageDir)) // <repo>/tests/fault → <repo>
	sourcePath := filepath.Join(repoRoot, "internal", "backupop", "dbdump.go")
	source, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("读取生产超时源文件 %s 失败：%v", sourcePath, err)
	}
	patched, err := withMinimalDumpTimeout(source, realTimeoutMinBudget)
	if err != nil {
		t.Fatalf("覆盖生产超时预算失败：%v", err)
	}

	workDir := t.TempDir()
	patchedPath := filepath.Join(workDir, "dbdump.go")
	if err := os.WriteFile(patchedPath, patched, 0o644); err != nil {
		t.Fatalf("写入最小预算源文件失败：%v", err)
	}
	overlayPath := filepath.Join(workDir, "overlay.json")
	overlayJSON, err := json.Marshal(map[string]map[string]string{
		"Replace": {sourcePath: patchedPath},
	})
	if err != nil {
		t.Fatalf("编码 -overlay 配置失败：%v", err)
	}
	if err := os.WriteFile(overlayPath, overlayJSON, 0o644); err != nil {
		t.Fatalf("写入 -overlay 配置失败：%v", err)
	}

	cmd := exec.Command(goBin, "test", "-overlay="+overlayPath, "-count=1", "-v", "-timeout=120s",
		"-run", "^TestRealTimeoutMysqldumpMinimalBudgetChild$", "./tests/fault/")
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), realTimeoutChildEnv+"=1")
	output, runErr := cmd.CombinedOutput()
	text := string(output)
	if runErr != nil {
		t.Fatalf("最小预算真实超时子进程失败：%v\n%s", runErr, text)
	}
	// 退出码 0 不足以证明实跑：必须命中子用例且没被 skip（-run 未命中也是 exit 0）。
	if strings.Contains(text, "--- SKIP") ||
		!strings.Contains(text, "--- PASS: TestRealTimeoutMysqldumpMinimalBudgetChild") ||
		!strings.Contains(text, "真实超时证据") {
		t.Fatalf("子进程未真实执行超时用例（skip 或未命中）：\n%s", text)
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "真实超时证据") {
			t.Log(strings.TrimSpace(line))
		}
	}
}

// TestRealTimeoutMysqldumpMinimalBudgetChild 在 -overlay 最小预算的测试构建里跑生产
// backup.create：真实子进程必须被 1s 预算终止并回收，失败可读且零半成品。
func TestRealTimeoutMysqldumpMinimalBudgetChild(t *testing.T) {
	requireRealFault(t)
	if os.Getenv(realTimeoutChildEnv) != "1" {
		skipRealFault(t, "该子用例只由父用例 TestRealTimeoutMysqldumpMinimalBudget 以 "+
			"-overlay 最小预算拉起；直接验收请运行 KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...")
	}
	requireBin(t, "sleep", "复现命令 `sh -c 'printf \"%s\\n\" \"$$\" > runner.pid; exec sleep 5'` "+
		"+ 1s 生产最小超时预算")

	dir := t.TempDir()
	backupDir := filepath.Join(dir, "backups")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		t.Fatalf("创建备份目录失败：%v", err)
	}
	// 替身脚本放在备份目录之外，避免脚本本身被算进「残留」。
	scriptDir := t.TempDir()
	dump := writeExecutable(t, filepath.Join(scriptDir, "fake-mysqldump.sh"), fakeMysqldumpSleepThroughBudget)
	opts := backupOptions(backupDir, dir, dump)

	started := time.Now()
	out := callBackupAsync("backup.create", dbCreateParams("kore_fault"), opts)
	pid := waitPIDFile(t, filepath.Join(scriptDir, "runner.pid"))
	outcome := awaitBackup(t, out)
	elapsed := time.Since(started)

	wantMessage := "mysqldump 超过 " + realTimeoutMinBudget.String() + " 未完成，已终止"
	requireReadableFailure(t, outcome, pluginapi.E_UPSTREAM, "mysqldump", wantMessage)
	if strings.Contains(outcome.perr.Message, "退出码") {
		t.Fatalf("超时被归因成退出码分支（不是生产 context 超时）：%q", outcome.perr.Message)
	}
	if elapsed < realTimeoutMinBudget {
		t.Fatalf("调用耗时 %s 短于生产最小预算 %s：超时不是预算到点触发的", elapsed, realTimeoutMinBudget)
	}
	if elapsed >= realTimeoutElapsedLimit {
		t.Fatalf("调用耗时 %s ≥ %s：真实子进程未被预算终止（可能等到了 sleep 5 自然退出）",
			elapsed, realTimeoutElapsedLimit)
	}
	requireProcessReaped(t, pid)

	jobErr := requireNoArchiveResidue(t, backupDir)
	if !strings.Contains(jobErr, "mysqldump") || !strings.Contains(jobErr, "未完成") {
		t.Fatalf("失败作业记录未如实落盘超时原因：%q", jobErr)
	}

	t.Logf("真实超时证据：生产 runner 拉起真实子进程 pid=%d（exec sleep 5），"+
		"生产最小预算 %s 到点后由 os/exec 终止并由生产 Wait 回收；backup.create 返回 %s（%q）；"+
		"耗时 %s（< %s）；kill(pid,0)=ESRCH；归档零残留（仅 .jobs/ 失败记录：%q）",
		pid, realTimeoutMinBudget, outcome.perr.Code, outcome.perr.Message,
		elapsed.Round(time.Millisecond), realTimeoutElapsedLimit, jobErr)
}

// withMinimalDumpTimeout 把生产源文件里的硬超时常量替换成给定预算；用于 -overlay
// 测试构建。匹配不到或匹配多处都直接失败，避免生产常量变化后用例悄悄失去约束。
func withMinimalDumpTimeout(source []byte, budget time.Duration) ([]byte, error) {
	matches := dbDumpTimeoutLine.FindAllSubmatchIndex(source, -1)
	if len(matches) != 1 {
		return nil, fmt.Errorf("生产超时常量 dbDumpTimeout 命中 %d 处，期望 1 处"+
			"（internal/backupop/dbdump.go 的常量形状变化时需同步更新本用例）", len(matches))
	}
	replacement := []byte(fmt.Sprintf("${1}time.Duration(%d)", int64(budget)))
	return dbDumpTimeoutLine.ReplaceAll(source, replacement), nil
}
