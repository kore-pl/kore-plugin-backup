package backupop

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// db 维度的执行边界：
//   - 只导出显式声明的单个库（库名走标识符白名单，不接受任意 SQL / 多余参数）；
//   - 连接信息来自插件配置（config.json，0600），密码只经 MYSQL_PWD / PGPASSWORD
//     环境变量传给子进程，**绝不进 argv**，也不写日志 / 结果；
//   - 导出文件落在备份目录下的临时 staging 目录（0700），打成 db/<database>.sql
//     （PostgreSQL 为 db/<database>.pg.sql）后删除；
//   - 子进程超时 30 分钟（与内核单任务硬上限同口径），不做后台常驻。
const (
	// dbDumpTimeout 是单库导出的硬超时。
	dbDumpTimeout = 30 * time.Minute
	// dbDumpStderrLimit 是保留的 stderr 上限，避免把大段输出写进错误与日志。
	dbDumpStderrLimit = 4096
	// dbStagingPrefix 是导出临时目录前缀（位于备份目录内，归档完成后删除）。
	dbStagingPrefix = ".stage-"
	// dbArchiveDir 是归档内数据库导出的目录名。
	dbArchiveDir = "db"
	// postgresArchiveSuffix 是 PostgreSQL 导出在归档内的后缀，用于恢复时识别引擎。
	postgresArchiveSuffix = ".pg.sql"
	// mysqlArchiveSuffix 是 MySQL 导出在归档内的后缀（与 0.6.0 一致，向后兼容）。
	mysqlArchiveSuffix = ".sql"
)

// dumpEnvAllowlist 是透传给数据库客户端的环境变量白名单：只保留定位客户端与本地化所需项。
var dumpEnvAllowlist = map[string]bool{
	"PATH": true, "HOME": true, "TMPDIR": true, "TMP": true, "TEMP": true,
	"LANG": true, "LC_ALL": true, "LC_CTYPE": true, "TZ": true,
}

// stagedFile 是已导出到 staging 的待归档文件。
type stagedFile struct {
	path string
	rel  string
	size int64
}

// archiveRelFor 返回一个库导出在归档内的相对路径。
//
// MySQL 保持 db/<database>.sql（0.6.0 起的既有格式，恢复侧继续认），
// PostgreSQL 用 db/<database>.pg.sql，让恢复侧无需 meta 也能判定引擎。
func archiveRelFor(engine, database string) string {
	if engine == EnginePostgres {
		return dbArchiveDir + "/" + database + postgresArchiveSuffix
	}
	return dbArchiveDir + "/" + database + mysqlArchiveSuffix
}

// validateDatabaseName 校验库名：字母数字下划线美元连字符，≤64，且不能以 - 开头（防参数注入）。
func validateDatabaseName(raw string) (string, *pluginapi.Error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", invalid("db 维度的 database 不能为空，请填写库名后重试")
	}
	if len(name) > 64 {
		return "", invalid("database 超过 64 字符上限，请缩短库名后重试")
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '$':
		case r == '-':
			if i == 0 {
				return "", invalid("database 不能以 - 开头，请换一个库名后重试")
			}
		default:
			return "", invalid("database 只允许字母、数字、下划线、美元符号与连字符，请改正后重试")
		}
	}
	return name, nil
}

// dumpDatabase 用一个引擎导出一个库到 staging，返回待归档文件与实测阶段。
func dumpDatabase(cfg EngineConfig, db DBSpec, stagingRoot string, progress func(entries int, bytes int64)) (stagedFile, JobStage, error) {
	started := time.Now()
	stage := JobStage{Name: "db_dump", StartedAt: started.UTC().Format(time.RFC3339)}
	fail := func(err error) (stagedFile, JobStage, error) {
		stage.FinishedAt = time.Now().UTC().Format(time.RFC3339)
		stage.DurationMS = time.Since(started).Milliseconds()
		return stagedFile{}, stage, err
	}
	database, perr := validateDatabaseName(db.Database)
	if perr != nil {
		return fail(newOpError(ErrInvalid, perr.Message))
	}
	engine, perr := NormalizeEngine(db.Engine)
	if perr != nil {
		return fail(newOpError(ErrInvalid, perr.Message))
	}
	cfg.Engine = engine
	if perr := ValidateEngineConfig(cfg); perr != nil {
		return fail(newOpError(ErrInvalid, perr.Message))
	}
	outDir := filepath.Join(stagingRoot, dbArchiveDir)
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return fail(newOpError(ErrInternal, "创建导出临时目录失败: "+err.Error()))
	}
	rel := archiveRelFor(engine, database)
	outPath := filepath.Join(stagingRoot, filepath.FromSlash(rel))
	size, err := dumpToFile(cfg, database, outPath)
	if err != nil {
		return fail(err)
	}
	stage.FinishedAt = time.Now().UTC().Format(time.RFC3339)
	stage.DurationMS = time.Since(started).Milliseconds()
	stage.Entries = 1
	stage.Bytes = size
	if progress != nil {
		progress(1, size)
	}
	return stagedFile{path: outPath, rel: rel, size: size}, stage, nil
}

// ValidateMySQLConfig 校验 db 维度连接配置；错误信息不包含密码。
//
// 保留旧名给配置层调用（配置层的字段仍是 db_*，引擎为 MySQL 时口径不变）。
func ValidateMySQLConfig(cfg MySQLConfig) *pluginapi.Error {
	return ValidateEngineConfig(EngineConfig{
		Engine:    EngineMySQL,
		Host:      cfg.Host,
		Port:      cfg.Port,
		User:      cfg.User,
		Password:  cfg.Password,
		DumpBin:   cfg.DumpBin,
		ClientBin: engineClientBin(cfg.DumpBin),
	})
}

// engineClientBin 由导出客户端路径推导查询客户端路径（同目录同名替换）。
//
// 只在没显式配置 client_bin 时使用：mysqldump → mysql，pg_dump → psql。
func engineClientBin(dumpBin string) string {
	base := filepath.Base(strings.TrimSpace(dumpBin))
	dir := filepath.Dir(strings.TrimSpace(dumpBin))
	replaced := strings.Replace(base, "mysqldump", "mysql", 1)
	replaced = strings.Replace(replaced, "pg_dump", "psql", 1)
	if dir == "." || dir == "" {
		return replaced
	}
	return filepath.Join(dir, replaced)
}

// dumpArgs 构造 MySQL 导出参数；密码绝不出现，值都以独立 argv 传递。
func dumpArgs(cfg MySQLConfig, database string) []string {
	return []string{
		"--host", strings.TrimSpace(cfg.Host),
		"--port", itoaPort(cfg.Port),
		"--user", strings.TrimSpace(cfg.User),
		"--single-transaction",
		"--quick",
		"--skip-lock-tables",
		"--no-tablespaces",
		"--default-character-set=utf8mb4",
		"--databases", database,
	}
}

// dumpEnv 只透传白名单环境变量，并把密码经 MYSQL_PWD 注入（旧值一律剔除）。
func dumpEnv(password string) []string { return engineEnv(EngineMySQL, password) }

// limitedWriter 是带上限的输出收集器：超过上限后静默丢弃后续内容。
type limitedWriter struct {
	buffer    *bytes.Buffer
	remaining int
}

// Write 实现 io.Writer。
func (w *limitedWriter) Write(p []byte) (int, error) {
	if w.remaining <= 0 {
		return len(p), nil
	}
	chunk := p
	if len(chunk) > w.remaining {
		chunk = chunk[:w.remaining]
	}
	w.buffer.Write(chunk)
	w.remaining -= len(chunk)
	return len(p), nil
}

// itoaPort 把端口转成十进制字符串。
func itoaPort(port int) string { return strconv.Itoa(port) }

// 编译期确认 limitedWriter 兼容 io.Writer（command.Stdout 的静态类型要求）。
var _ io.Writer = (*limitedWriter)(nil)
