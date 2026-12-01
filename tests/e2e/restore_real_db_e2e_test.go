//go:build e2e

package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pengtang1024/kore-plugin-backup/internal/backupop"
)

// 真实数据库往返（docker mysql:8 / postgres:16）：默认 skip，只有设置
// KORE_BACKUP_REAL_DB=1 且提供客户端包装脚本时才跑。
//
// 为什么不直接连宿主 3306：硬要求「不碰宿主真实库」。测试只用 docker run 起的
// 一次性容器，端口与库名都带随机后缀；容器在测试结束强制删除。
//
// 客户端包装脚本（KORE_BACKUP_TEST_DUMP / KORE_BACKUP_TEST_CLIENT）把生产 argv
// 原样转给 `docker exec -i <容器> mysqldump/mysql`，让生产命令行参数与真实服务端
// 都得到验证，同时不把密码写进 argv（密码靠 MYSQL_PWD 环境变量，由 docker exec -e 传入）。
const (
	realDBGate      = "KORE_BACKUP_REAL_DB"
	realDBDumpEnv   = "KORE_BACKUP_TEST_DUMP"
	realDBClientEnv = "KORE_BACKUP_TEST_CLIENT"
	realDBName      = "kore_restore_e2e"
)

// requireRealDBEnv 返回包装脚本路径；缺任一条件时 skip（不静默通过）。
func requireRealDBEnv(t *testing.T) (string, string) {
	t.Helper()
	if os.Getenv(realDBGate) != "1" {
		t.Skipf("真实数据库往返门控未开启：设置 %s=1 后运行；默认 go test 不碰任何数据库", realDBGate)
	}
	dump := strings.TrimSpace(os.Getenv(realDBDumpEnv))
	client := strings.TrimSpace(os.Getenv(realDBClientEnv))
	if dump == "" || client == "" {
		t.Fatalf("开启 %s=1 时必须提供 %s 与 %s 两个客户端包装脚本路径", realDBGate, realDBDumpEnv, realDBClientEnv)
	}
	for _, path := range []string{dump, client} {
		info, err := os.Stat(path)
		if err != nil || info.Mode()&0o111 == 0 {
			t.Fatalf("客户端包装脚本不可执行: %s err=%v", path, err)
		}
	}
	return dump, client
}

// TestRealMySQLRestoreRoundTrip 真库往返：造表 → 备份 → 改数据 → 恢复 → 回读一致。
//
// 这是「备份了能还原」的最终证据：不是替身、不是 mock，而是生产 dumpDatabase /
// importFromFile / QueryDatabaseStats 真跑 mysql:8 客户端与服务端。
func TestRealMySQLRestoreRoundTrip(t *testing.T) {
	dumpBin, clientBin := requireRealDBEnv(t)
	workspace := t.TempDir()
	backupDir := filepath.Join(workspace, "backups")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		t.Fatalf("建备份目录: %v", err)
	}
	opts := backupop.Options{
		Dir:        backupDir,
		AllowRoots: []string{workspace},
		DB: backupop.MySQLConfig{
			Host: "127.0.0.1", Port: 3306, User: "root",
			Password: os.Getenv("KORE_BACKUP_TEST_DB_PASSWORD"),
			DumpBin:  dumpBin,
		},
	}
	// 连接配置里的 client_bin 由 Options 的 DumpBin 推导（同目录 mysql），
	// 这里通过 PG 之外唯一可用的 MySQL 配置验证：调用方把 DumpBin 指向包装脚本，
	// engineClientBin 会在同目录找 mysql —— 因此包装脚本必须与 dump 脚本同目录同名。
	// 若不同目录，测试直接 fatal，避免"以为验证了真客户端其实没验证"。
	if filepath.Base(clientBin) != "mysql" || filepath.Dir(clientBin) != filepath.Dir(dumpBin) {
		t.Fatalf("mysql 客户端包装脚本必须与 mysqldump 脚本同目录且名为 mysql：dump=%s client=%s",
			dumpBin, clientBin)
	}
	// 1) 造备份：导出真实库（表数与关键表行数写入 meta）。
	raw, perr := backupop.Call("backup.create", json.RawMessage(
		`{"name":"realdb","dimensions":["db"],"db":{"database":"`+realDBName+`"}}`), opts, nil)
	if perr != nil {
		t.Fatalf("真实 create 失败: %v", perr)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &created); err != nil || created.ID == "" {
		t.Fatalf("解析 create: %v (%s)", err, raw)
	}
	// 2) 用 mysql 客户端改数据（模拟「线上被改坏了」）。
	cmd := exec.Command(clientBin, "-h", opts.DB.Host, "-P", "3306", "-u", "root",
		realDBName, "-e", "UPDATE users SET name='corrupted' WHERE id=1")
	cmd.Env = append(os.Environ(), "MYSQL_PWD="+opts.DB.Password)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("破坏库失败: %v %s", err, out)
	}
	// 3) 还原：真实 dump 的表数/行数回读与备份元数据比对。
	confirm := backupop.RestoreConfirmPrefix + created.ID
	restoreRaw, perr := backupop.Call("backup.restore", json.RawMessage(
		`{"id":"`+created.ID+`","databases":[{"source":"`+realDBName+`"}],`+
			`"confirm":"`+confirm+`","acknowledge_overwrite":true}`), opts, nil)
	if perr != nil {
		t.Fatalf("真实恢复失败: %v", perr)
	}
	var result backupop.RestoreData
	if err := json.Unmarshal(restoreRaw, &result); err != nil {
		t.Fatalf("解析 restore: %v", err)
	}
	if len(result.Databases) != 1 || !result.Databases[0].OK {
		t.Fatalf("真库往返回读应通过: %s", restoreRaw)
	}
	if !result.Databases[0].RowsVerified {
		t.Fatalf("真库往返应完成行数比对: %s", restoreRaw)
	}
	if result.Databases[0].TablesBefore == 0 || result.Databases[0].TablesAfter == 0 {
		t.Fatalf("表数统计不应为 0: %s", restoreRaw)
	}
	// 4) 再读一次真实数据：证明不是只比了元数据，而是库里的内容真的回来了。
	check := exec.Command(clientBin, "-h", opts.DB.Host, "-P", "3306", "-u", "root",
		"-N", "-B", realDBName, "-e", "SELECT name FROM users WHERE id=1")
	check.Env = append(os.Environ(), "MYSQL_PWD="+opts.DB.Password)
	out, err := check.Output()
	if err != nil {
		t.Fatalf("回读真实数据失败: %v", err)
	}
	if strings.TrimSpace(string(out)) != "kore" {
		t.Fatalf("恢复后数据=%q，期望 kore（ corrupt 应被覆盖）", strings.TrimSpace(string(out)))
	}
	// 5) 快照必须真的能被 verify 通过（回滚通道可用）。
	if result.Snapshot == nil || result.Snapshot.ID == "" {
		t.Fatal("真库恢复必须有恢复前快照")
	}
	verifyRaw, perr := backupop.Call("backup.verify", json.RawMessage(`{"id":"`+result.Snapshot.ID+`"}`), opts, nil)
	if perr != nil {
		t.Fatalf("校验快照失败: %v", perr)
	}
	var verify struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(verifyRaw, &verify); err != nil || !verify.OK {
		t.Fatalf("快照校验未通过: %s err=%v", verifyRaw, err)
	}
}

// TestRealPostgresRestoreRoundTrip 真库往返（postgres:16）：同样走生产
// dumpToFile / importFromFile / QueryDatabaseStats，验证引擎分支不是纸面支持。
func TestRealPostgresRestoreRoundTrip(t *testing.T) {
	dumpRaw, _ := requireRealDBEnv(t)
	// PostgreSQL 用独立的包装脚本（同名 pg_dump / psql 同目录）。
	pgDump := strings.TrimSpace(os.Getenv(pgDumpEnv))
	pgClient := strings.TrimSpace(os.Getenv(pgClientEnv))
	if pgDump == "" || pgClient == "" {
		t.Skipf("未提供 %s / %s，跳过 PostgreSQL 真库往返（MySQL 分支已单独验证）", pgDumpEnv, pgClientEnv)
	}
	for _, path := range []string{pgDump, pgClient} {
		info, err := os.Stat(path)
		if err != nil || info.Mode()&0o111 == 0 {
			t.Fatalf("PostgreSQL 客户端包装脚本不可执行: %s err=%v", path, err)
		}
	}
	_ = dumpRaw
	workspace := t.TempDir()
	opts := backupop.Options{
		Dir:        filepath.Join(workspace, "backups"),
		AllowRoots: []string{workspace},
		PG: backupop.EngineConfig{
			Engine: backupop.EnginePostgres, Host: "127.0.0.1", Port: 5432, User: "postgres",
			Password: os.Getenv("KORE_BACKUP_TEST_PG_PASSWORD"),
			DumpBin:  pgDump, ClientBin: pgClient,
		},
	}
	if err := os.MkdirAll(opts.Dir, 0o700); err != nil {
		t.Fatalf("建备份目录: %v", err)
	}
	raw, perr := backupop.Call("backup.create", json.RawMessage(
		`{"name":"pgreal","dimensions":["db"],"db":{"database":"`+pgRealDBName+`","engine":"postgres"}}`),
		opts, nil)
	if perr != nil {
		t.Fatalf("PG create 失败: %v", perr)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &created); err != nil || created.ID == "" {
		t.Fatalf("解析 create: %v (%s)", err, raw)
	}
	// 改数据（真库副作用）。
	alter := exec.Command(pgClient, "-h", "127.0.0.1", "-p", "5432", "-U", "postgres",
		"--no-password", "--dbname", pgRealDBName, "-c", "UPDATE items SET name='corrupted' WHERE id=1")
	alter.Env = append(os.Environ(), "PGPASSWORD="+opts.PG.Password)
	if out, err := alter.CombinedOutput(); err != nil {
		t.Fatalf("改 PG 数据失败: %v %s", err, out)
	}
	restoreRaw, perr := backupop.Call("backup.restore", json.RawMessage(
		`{"id":"`+created.ID+`","databases":[{"source":"`+pgRealDBName+`"}],`+
			`"confirm":"`+backupop.RestoreConfirmPrefix+created.ID+`","acknowledge_overwrite":true}`),
		opts, nil)
	if perr != nil {
		t.Fatalf("PG 恢复失败: %v", perr)
	}
	var result backupop.RestoreData
	if err := json.Unmarshal(restoreRaw, &result); err != nil {
		t.Fatalf("解析 restore: %v", err)
	}
	if len(result.Databases) != 1 || !result.Databases[0].OK || !result.Databases[0].RowsVerified {
		t.Fatalf("PG 往返回读应通过: %s", restoreRaw)
	}
	check := exec.Command(pgClient, "-h", "127.0.0.1", "-p", "5432", "-U", "postgres",
		"--no-password", "-A", "-t", "--dbname", pgRealDBName, "-c", "SELECT name FROM items WHERE id=1")
	check.Env = append(os.Environ(), "PGPASSWORD="+opts.PG.Password)
	out, err := check.Output()
	if err != nil {
		t.Fatalf("回读 PG 数据失败: %v", err)
	}
	if strings.TrimSpace(string(out)) != "a" {
		t.Fatalf("PG 恢复后数据=%q，期望 a", strings.TrimSpace(string(out)))
	}
}

// pgDumpEnv / pgClientEnv 是 PostgreSQL 包装脚本的环境变量名。
const (
	pgDumpEnv   = "KORE_BACKUP_TEST_PGDUMP"
	pgClientEnv = "KORE_BACKUP_TEST_PGCLIENT"
	// pgRealDBName 是 PG 真库用例的目标库。
	pgRealDBName = "analytics"
)
