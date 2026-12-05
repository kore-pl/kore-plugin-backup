//go:build linux

// 真实故障套件（task-132）的公共夹具：环境门控、skip 原文打印、真实方法调用与残留断言。
//
// 三类真实注入——真实子进程 SIGKILL、真实内核 ENOSPC、真实 cgroup 内存软限——都由
// KORE_REAL_FAULT=1 门控：未开启时 `go test ./tests/fault/...` 只跑进程内合成用例，
// 真实用例打印 skip 原因（含可复现命令）后跳过。skip 不是通过；真实注入由
// `KORE_REAL_FAULT=1 go test -count=1 ./tests/fault/...` 单独验收。
package fault

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pengtang1024/kore-plugin-backup/internal/backupop"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

const (
	// realFaultGate 是真实故障套件的环境门控：只有值为 "1" 时才真正注入。
	realFaultGate = "KORE_REAL_FAULT"

	// realCallBudget 是注入故障后等待方法收敛的上限：故障方法必须返回，不能挂住。
	realCallBudget = 30 * time.Second

	// realRunnerReadyTimeout 是等待替身把自身 PID 写入文件的上限。
	realRunnerReadyTimeout = 10 * time.Second

	// realJobsDir 是作业记录子目录名，与 backupop 内部常量同值；
	// 失败作业记录是设计内的可观测性落盘，不算“半成品残留”。
	realJobsDir = ".jobs"
)

// requireRealFault 检查门控；未开启时 skip 并打印原因。
// 原因用 fmt.Printf 主动打印：不加 -v 的 `go test` 不显示 Skip 消息，门控跳过必须在
// 默认输出里可见——否则「静默跳过」和「真的通过」在日志上无法区分。
func requireRealFault(t *testing.T) {
	t.Helper()
	if os.Getenv(realFaultGate) == "1" {
		return
	}
	reason := fmt.Sprintf(
		"环境门控未开启：只有 %s=1 才运行真实故障用例；当前 %s=%q（默认 go test 不碰真实子进程与超时预算/内核 ENOSPC/cgroup 内存软限）",
		realFaultGate, realFaultGate, os.Getenv(realFaultGate))
	fmt.Printf("[SKIP] %s: %s\n", t.Name(), reason)
	t.Skip(reason)
}

// skipRealFault 打印 skip 原因（含复现命令与原始输出）并跳过当前用例。
func skipRealFault(t *testing.T, reason string) {
	t.Helper()
	fmt.Printf("[SKIP] %s: %s\n", t.Name(), reason)
	t.Skip(reason)
}

// requireBin 返回 PATH 中的可执行文件绝对路径；缺失时 skip 并打印复现命令。
func requireBin(t *testing.T, name, hint string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		skipRealFault(t, fmt.Sprintf("不可用环境：PATH 中无 %s（%v）；%s", name, err, hint))
	}
	return path
}

// writeExecutable 写一个 0755 的可执行脚本文件，返回其绝对路径。
func writeExecutable(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("写入可执行替身脚本 %s 失败：%v", path, err)
	}
	return path
}

// backupOptions 构造真实执行面的方法配置：备份目录、站点白名单根与 mysqldump 替身。
func backupOptions(backupDir, allowRoot, dumpBin string) backupop.Options {
	return backupop.Options{
		Dir:        backupDir,
		AllowRoots: []string{allowRoot},
		DB: backupop.MySQLConfig{
			Host:    "127.0.0.1",
			Port:    3306,
			User:    "kore_fault",
			DumpBin: dumpBin,
		},
	}
}

// backupOutcome 是一次方法调用的返回：协议结果与错误二选一。
type backupOutcome struct {
	raw  json.RawMessage
	perr *pluginapi.Error
}

// callBackupAsync 在 goroutine 里跑一次 backupop.Call（exec 传 nil → 生产 realFS）。
// 调用方负责先把真实子进程跑起来、注入故障，再收结果。
func callBackupAsync(method, params string, opts backupop.Options) <-chan backupOutcome {
	out := make(chan backupOutcome, 1)
	go func() {
		raw, perr := backupop.Call(method, json.RawMessage(params), opts, nil)
		out <- backupOutcome{raw: raw, perr: perr}
	}()
	return out
}

// awaitBackup 在预算内收结果；超时即失败（真实故障注入后方法必须收敛）。
func awaitBackup(t *testing.T, out <-chan backupOutcome) backupOutcome {
	t.Helper()
	select {
	case outcome := <-out:
		return outcome
	case <-time.After(realCallBudget):
		t.Fatalf("真实故障注入后方法 %s 内未返回（挂住）", realCallBudget)
		return backupOutcome{}
	}
}

// requireReadableFailure 断言「失败但可读、绝不静默成功」：
// 不得返回结果体、必须有协议错误码、message 非空且含指定片段。
func requireReadableFailure(t *testing.T, outcome backupOutcome, wantCode string, wantMessage ...string) {
	t.Helper()
	if outcome.perr == nil {
		t.Fatalf("真实故障注入后方法返回成功（静默成功），结果体：%s", outcome.raw)
	}
	if outcome.raw != nil {
		t.Fatalf("失败时不得返回结果体：%s", outcome.raw)
	}
	if outcome.perr.Code != wantCode {
		t.Fatalf("错误码 = %q，期望 %q（message=%q）", outcome.perr.Code, wantCode, outcome.perr.Message)
	}
	if strings.TrimSpace(outcome.perr.Message) == "" {
		t.Fatalf("错误码 %q 带空 message：错误不可读", outcome.perr.Code)
	}
	for _, want := range wantMessage {
		if !strings.Contains(outcome.perr.Message, want) {
			t.Fatalf("错误信息 %q 未含 %q", outcome.perr.Message, want)
		}
	}
}

// dbCreateParams 构造 db 维度的 backup.create 参数（连接信息来自 Options.DB）。
func dbCreateParams(database string) string {
	return `{"name":"fault","dimensions":["db"],"db":{"database":` + quoteJSON(database) + `}}`
}

// siteCreateParams 构造 site 维度的 backup.create 参数。
func siteCreateParams(source string) string {
	return `{"name":"fault","paths":[` + quoteJSON(source) + `]}`
}

// quoteJSON 把字符串编码成 JSON 字符串字面量（路径含特殊字符时也不拼错）。
func quoteJSON(value string) string {
	data, err := json.Marshal(value)
	if err != nil {
		panic("编码 JSON 字符串失败: " + err.Error())
	}
	return string(data)
}

// requireNoArchiveResidue 断言失败后没有半成品归档：备份目录顶层除 .jobs/ 外零残留，
// 且不存在 .tar / .tar.gz / .sha256 / .meta.json / .stage-* 任何产物。
// 返回失败作业记录里的错误文本（生产路径必须把失败如实落盘）。
func requireNoArchiveResidue(t *testing.T, backupDir string) string {
	t.Helper()
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		t.Fatalf("读取备份目录失败：%v", err)
	}
	residue := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.Name() == realJobsDir && entry.IsDir() {
			continue
		}
		residue = append(residue, entry.Name())
	}
	if len(residue) != 0 {
		t.Fatalf("备份失败后目录仍有残留：%v（期望只剩 %s/ 失败作业记录）", residue, realJobsDir)
	}
	for _, pattern := range []string{"*.tar", "*.tar.gz", "*.sha256", "*.meta.json", ".stage-*"} {
		matches, err := filepath.Glob(filepath.Join(backupDir, pattern))
		if err != nil {
			t.Fatalf("枚举残留模式 %q 失败：%v", pattern, err)
		}
		if len(matches) != 0 {
			t.Fatalf("备份失败后仍残留 %q：%v", pattern, matches)
		}
	}
	return failedJobError(t, backupDir)
}

// failedJobError 读取本次失败作业记录，断言状态为 failed 且错误文本非空。
func failedJobError(t *testing.T, backupDir string) string {
	t.Helper()
	jobsDir := filepath.Join(backupDir, realJobsDir)
	entries, err := os.ReadDir(jobsDir)
	if err != nil {
		t.Fatalf("读取作业记录目录失败（失败没有被落盘）：%v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("%s/ 记录数 = %d，期望 1（本次作业的最终失败记录）", realJobsDir, len(entries))
	}
	data, err := os.ReadFile(filepath.Join(jobsDir, entries[0].Name()))
	if err != nil {
		t.Fatalf("读取作业记录 %s 失败：%v", entries[0].Name(), err)
	}
	var record struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatalf("解析作业记录 %s 失败：%v（原文：%s）", entries[0].Name(), err, data)
	}
	if record.Status != "failed" {
		t.Fatalf("作业记录状态 = %q，期望 failed（失败被记成成功）：%s", record.Status, data)
	}
	if strings.TrimSpace(record.Error) == "" {
		t.Fatalf("作业记录 status=failed 但 error 为空（失败不可读）：%s", data)
	}
	return record.Error
}

// waitPIDFile 等待替身进程把自身 PID 写进文件（真实子进程已 exec 起来的证据）。
func waitPIDFile(t *testing.T, path string) int {
	t.Helper()
	pid, err := readPIDFile(path, realRunnerReadyTimeout)
	if err != nil {
		t.Fatalf("等待替身登记 PID 失败：%v", err)
	}
	return pid
}

// readPIDFile 轮询读取 PID 文件，直到超时。
func readPIDFile(path string, timeout time.Duration) (int, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			var pid int
			if _, scanErr := fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &pid); scanErr == nil && pid > 0 {
				return pid, nil
			}
			lastErr = fmt.Errorf("PID 文件内容非法：%q", string(data))
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("等待 %s 超时（%s）：%v", path, timeout, lastErr)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// requireProcessReaped 断言进程已被生产 runner 的 Wait 回收：kill(pid, 0) 必须是 ESRCH。
func requireProcessReaped(t *testing.T, pid int) {
	t.Helper()
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("真实子进程 pid=%d 未被回收（kill(pid,0)=%v，期望 ESRCH）", pid, err)
	}
}

// lastLine 取多行输出的最后一条非空行（错误里带原文，不刷屏）。
func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}
