package backupop

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// db 维度的引擎抽象：MySQL 与 PostgreSQL 共用「列表 / 导出 / 导入 / 统计」四个动作，
// 差别只在客户端命令与统计 SQL。所有动作都：
//   - 只用独立 argv（不经 shell），库名与表名走标识符白名单；
//   - 密码只经环境变量（MYSQL_PWD / PGPASSWORD）传递，**绝不进 argv、日志与结果**；
//   - 有硬超时（单步 30 分钟，统计 60 秒），不做后台常驻、不重试。
const (
	// EngineMySQL 是 MySQL / MariaDB（mysqldump + mysql 客户端）。
	EngineMySQL = "mysql"
	// EnginePostgres 是 PostgreSQL（pg_dump + psql 客户端）。
	EnginePostgres = "postgres"

	// dbQueryTimeout 是「列表 / 统计」这类只读查询的硬超时。
	dbQueryTimeout = 60 * time.Second
	// dbImportTimeout 是单库导入的硬超时（与导出同口径）。
	dbImportTimeout = 30 * time.Minute
	// dbStatsKeyTables 是记录/比对行数的关键表上限（按体量取前 N 张）。
	dbStatsKeyTables = 5
	// dbStderrLimit 是保留的客户端 stderr 上限。
	dbStderrLimit = 4096
)

// EngineConfig 是一个数据库引擎的连接与客户端配置。
//
// Password 只来自插件配置（0600），只经环境变量传给子进程。
type EngineConfig struct {
	// Engine 是引擎：mysql / postgres。
	Engine string
	// Host / Port / User / Password 是连接信息。
	Host     string
	Port     int
	User     string
	Password string
	// DumpBin 是导出客户端（mysqldump / pg_dump）。
	DumpBin string
	// ClientBin 是查询与导入客户端（mysql / psql）。
	ClientBin string
}

// NormalizeEngine 归一引擎名：空串按 mysql；其余只接受 mysql / postgres。
func NormalizeEngine(raw string) (string, *pluginapi.Error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", EngineMySQL:
		return EngineMySQL, nil
	case EnginePostgres:
		return EnginePostgres, nil
	default:
		return "", invalid("db_engine 仅支持 mysql 或 postgres，请改为其中之一后重试，收到: " + raw)
	}
}

// ValidateEngineConfig 校验引擎连接配置；错误信息不含密码。
func ValidateEngineConfig(cfg EngineConfig) *pluginapi.Error {
	engine, perr := NormalizeEngine(cfg.Engine)
	if perr != nil {
		return perr
	}
	host := strings.TrimSpace(cfg.Host)
	if host == "" {
		return invalid("需要先配置数据库主机（" + hostKeyFor(engine) + "）")
	}
	if len(host) > 255 || strings.ContainsAny(host, " \t\r\n\x00") {
		return invalid("数据库主机非法：不能含空白或控制字符，请检查主机地址后重试")
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return invalid("数据库端口必须在 1–65535 之间，请改成有效端口后重试")
	}
	user := strings.TrimSpace(cfg.User)
	if user == "" {
		return invalid("需要先配置数据库用户（" + userKeyFor(engine) + "）")
	}
	if len(user) > 64 || strings.ContainsAny(user, " \t\r\n\x00") || strings.HasPrefix(user, "-") {
		return invalid("数据库用户非法：不能含空白、控制字符或以 - 开头，请检查用户名后重试")
	}
	if strings.ContainsRune(cfg.Password, 0) || len(cfg.Password) > 1024 {
		return invalid("数据库密码非法，请检查密码后重试")
	}
	if strings.TrimSpace(cfg.DumpBin) == "" || strings.ContainsAny(cfg.DumpBin, "\x00\r\n") {
		return invalid("数据库导出客户端路径非法：不能为空或含控制字符，请在插件配置里改正后重试")
	}
	if strings.TrimSpace(cfg.ClientBin) == "" || strings.ContainsAny(cfg.ClientBin, "\x00\r\n") {
		return invalid("数据库客户端路径非法：不能为空或含控制字符，请在插件配置里改正后重试")
	}
	return nil
}

// hostKeyFor / userKeyFor 只用于错误文案，指向配置面板里对应的字段名。
func hostKeyFor(engine string) string {
	if engine == EnginePostgres {
		return "pg_host"
	}
	return "db_host"
}

// userKeyFor 返回用户字段名。
func userKeyFor(engine string) string {
	if engine == EnginePostgres {
		return "pg_user"
	}
	return "db_user"
}

// passwordEnv 返回该引擎的密码环境变量名。
func passwordEnv(engine string) string {
	if engine == EnginePostgres {
		return "PGPASSWORD"
	}
	return "MYSQL_PWD"
}

// engineEnv 只透传白名单环境变量，并注入密码变量（旧值一律剔除）。
func engineEnv(engine, password string) []string {
	env := make([]string, 0, 16)
	keep := dumpEnvAllowlist
	for _, item := range os.Environ() {
		key, _, ok := strings.Cut(item, "=")
		if !ok || !keep[key] {
			continue
		}
		env = append(env, item)
	}
	if password != "" {
		env = append(env, passwordEnv(engine)+"="+password)
	}
	return env
}

// connectionArgs 返回两个引擎共有的连接参数（独立 argv 元素）。
func connectionArgs(cfg EngineConfig, engine string) []string {
	args := []string{
		"--host", strings.TrimSpace(cfg.Host),
		"--port", strconv.Itoa(cfg.Port),
		"--user", strings.TrimSpace(cfg.User),
	}
	if engine == EnginePostgres {
		// 非交互：任何凭据缺失都直接失败，不弹提示、不挂住。
		args = append(args, "--no-password")
	}
	return args
}

// ListDatabases 列出引擎上的可恢复库（系统库按引擎口径排除）。
//
// 只读：只跑一条 SELECT，不改任何数据。
func ListDatabases(cfg EngineConfig) ([]string, error) {
	engine, perr := NormalizeEngine(cfg.Engine)
	if perr != nil {
		return nil, newOpError(ErrInvalid, perr.Message)
	}
	if perr := ValidateEngineConfig(cfg); perr != nil {
		return nil, newOpError(ErrInvalid, perr.Message)
	}
	query := "SHOW DATABASES"
	if engine == EnginePostgres {
		query = "SELECT datname FROM pg_database WHERE datistemplate = false AND datallowconn = true ORDER BY datname"
	}
	out, err := runClient(cfg, engine, queryArgs(cfg, engine, "", query), dbQueryTimeout)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, 16)
	for _, line := range strings.Split(out, "\n") {
		name := strings.TrimSpace(line)
		if name == "" || isSystemDatabase(engine, name) {
			continue
		}
		if _, perr := validateDatabaseName(name); perr != nil {
			continue
		}
		names = append(names, name)
	}
	return names, nil
}

// isSystemDatabase 判定系统库：这些库不参与「可备份库」清单，也不允许作为恢复目标。
func isSystemDatabase(engine, name string) bool {
	switch engine {
	case EnginePostgres:
		switch name {
		case "postgres", "template0", "template1":
			return true
		}
		return false
	default:
		switch name {
		case "information_schema", "performance_schema", "mysql", "sys":
			return true
		}
		return false
	}
}

// queryArgs 构造「执行一条只读 SQL」的客户端参数（非交互、无表头、单列输出）。
//
// MySQL 与 PostgreSQL 的旗标不同，集中在一处，避免每个调用点各拼一套。
func queryArgs(cfg EngineConfig, engine, database, query string) []string {
	if engine == EnginePostgres {
		args := append(connectionArgs(cfg, engine), "-A", "-t", "-v", "ON_ERROR_STOP=1")
		if database != "" {
			args = append(args, "--dbname", database)
		}
		return append(args, "-c", query)
	}
	args := append(connectionArgs(cfg, engine), "-N", "-B")
	if database != "" {
		args = append(args, "--database", database)
	}
	return append(args, "-e", query)
}

// runClient 执行一次客户端调用并返回 stdout；失败映射为可读错误。
func runClient(cfg EngineConfig, engine string, args []string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	command := exec.CommandContext(ctx, cfg.ClientBin, args...)
	command.Env = engineEnv(engine, cfg.Password)
	var stdout, stderr bytes.Buffer
	command.Stdout = &limitedWriter{buffer: &stdout, remaining: 4 << 20}
	command.Stderr = &limitedWriter{buffer: &stderr, remaining: dbStderrLimit}
	if err := command.Run(); err != nil {
		return "", clientError(engine, "读取库列表", err, ctx, stderr.String())
	}
	return stdout.String(), nil
}

// clientError 把客户端失败映射为可分类错误；detail 压成单行并截断。
func clientError(engine, action string, runErr error, ctx context.Context, stderr string) error {
	detail := strings.Join(strings.Fields(stderr), " ")
	if len(detail) > 300 {
		detail = detail[:300]
	}
	bin := cfgBinLabel(engine)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return newOpError(ErrUpstream, fmt.Sprintf("%s(%s) 超过 %s 未完成，已终止", action, bin, dbQueryTimeout))
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		message := fmt.Sprintf("%s：%s 退出码 %d", action, bin, exitErr.ExitCode())
		if detail != "" {
			message += ": " + detail
		}
		return newOpError(ErrUpstream, message)
	}
	if errors.Is(runErr, exec.ErrNotFound) || errors.Is(runErr, os.ErrNotExist) {
		return newOpError(ErrUnsupported,
			"未找到 "+bin+" 客户端：安装数据库客户端，或把客户端路径配置指向可执行文件绝对路径")
	}
	return newOpError(ErrInternal, action+" 启动失败: "+runErr.Error())
}

// cfgBinLabel 只用于错误文案里的客户端名。
func cfgBinLabel(engine string) string {
	if engine == EnginePostgres {
		return "psql"
	}
	return "mysql"
}

// dumpBinLabel 返回导出客户端名（错误文案用）。
func dumpBinLabel(engine string) string {
	if engine == EnginePostgres {
		return "pg_dump"
	}
	return "mysqldump"
}

// dumpToFile 把一个库导出到 outPath；返回实测字节数。
//
// 导出参数按引擎分别构造，密码仍只经环境变量。
func dumpToFile(cfg EngineConfig, database, outPath string) (int64, error) {
	engine, perr := NormalizeEngine(cfg.Engine)
	if perr != nil {
		return 0, newOpError(ErrInvalid, perr.Message)
	}
	if _, perr := validateDatabaseName(database); perr != nil {
		return 0, newOpError(ErrInvalid, perr.Message)
	}
	if perr := ValidateEngineConfig(cfg); perr != nil {
		return 0, newOpError(ErrInvalid, perr.Message)
	}
	file, err := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, newOpError(ErrInternal, "创建导出文件失败: "+err.Error())
	}
	ctx, cancel := context.WithTimeout(context.Background(), dbDumpTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, cfg.DumpBin, dumpArgsFor(cfg, engine, database)...)
	command.Env = engineEnv(engine, cfg.Password)
	var stderr bytes.Buffer
	command.Stderr = &limitedWriter{buffer: &stderr, remaining: dbDumpStderrLimit}
	command.Stdout = file
	runErr := command.Run()
	closeErr := file.Close()
	if runErr != nil {
		detail := strings.Join(strings.Fields(stderr.String()), " ")
		if len(detail) > 300 {
			detail = detail[:300]
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return 0, newOpError(ErrUpstream, fmt.Sprintf("%s 超过 %s 未完成，已终止", dumpBinLabel(engine), dbDumpTimeout))
		}
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			message := dumpBinLabel(engine) + " 退出码 " + strconv.Itoa(exitErr.ExitCode())
			if detail != "" {
				message += ": " + detail
			}
			return 0, newOpError(ErrUpstream, message)
		}
		if errors.Is(runErr, exec.ErrNotFound) || errors.Is(runErr, os.ErrNotExist) {
			return 0, newOpError(ErrUnsupported,
				"未找到 "+dumpBinLabel(engine)+" 客户端：安装数据库客户端，或把导出客户端路径配置指向可执行文件绝对路径")
		}
		return 0, newOpError(ErrInternal, "启动 "+dumpBinLabel(engine)+" 失败: "+runErr.Error())
	}
	if closeErr != nil {
		return 0, newOpError(ErrInternal, "关闭导出文件失败: "+closeErr.Error())
	}
	info, err := os.Stat(outPath)
	if err != nil {
		return 0, newOpError(ErrInternal, "读取导出文件大小失败: "+err.Error())
	}
	return info.Size(), nil
}

// dumpArgsFor 按引擎构造导出参数；密码绝不出现。
func dumpArgsFor(cfg EngineConfig, engine, database string) []string {
	if engine == EnginePostgres {
		args := append(connectionArgs(cfg, engine),
			"--no-owner", "--no-acl", "--clean", "--if-exists", "--format=plain")
		return append(args, "--dbname", database)
	}
	args := dumpArgs(MySQLConfig{
		Host: cfg.Host, Port: cfg.Port, User: cfg.User, Password: cfg.Password, DumpBin: cfg.DumpBin,
	}, database)
	return args
}

// importFromFile 把一个 .sql 文件导入目标库。
//
// 语义：**覆盖式恢复**（MySQL 侧先用 DROP/CREATE 由 dump 自带语句完成；PostgreSQL 侧导出带
// --clean --if-exists）。失败时返回可读错误，由调用方决定是否用快照回滚。
func importFromFile(cfg EngineConfig, database, sqlPath string) error {
	engine, perr := NormalizeEngine(cfg.Engine)
	if perr != nil {
		return newOpError(ErrInvalid, perr.Message)
	}
	if _, perr := validateDatabaseName(database); perr != nil {
		return newOpError(ErrInvalid, perr.Message)
	}
	if perr := ValidateEngineConfig(cfg); perr != nil {
		return newOpError(ErrInvalid, perr.Message)
	}
	file, err := os.Open(sqlPath)
	if err != nil {
		return newOpError(ErrInternal, "打开待导入 SQL 失败: "+err.Error())
	}
	defer func() { _ = file.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), dbImportTimeout)
	defer cancel()
	var args []string
	if engine == EnginePostgres {
		// SQL 经 stdin 送入，不用 --file：--file 要求客户端能读到宿主路径，
		// 一旦 psql 跑在容器/远端（或备份目录不可见）就会 "No such file or directory"。
		// stdin 对所有部署形态都成立，也不把宿主路径暴露给客户端。
		args = append(connectionArgs(cfg, engine),
			"--set", "ON_ERROR_STOP=1", "--dbname", database)
	} else {
		args = append(connectionArgs(cfg, engine),
			"--default-character-set=utf8mb4", database)
	}
	command := exec.CommandContext(ctx, cfg.ClientBin, args...)
	command.Env = engineEnv(engine, cfg.Password)
	command.Stdin = file
	var stderr bytes.Buffer
	command.Stderr = &limitedWriter{buffer: &stderr, remaining: dbStderrLimit}
	if err := command.Run(); err != nil {
		detail := strings.Join(strings.Fields(stderr.String()), " ")
		if len(detail) > 300 {
			detail = detail[:300]
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return newOpError(ErrUpstream, fmt.Sprintf("导入超过 %s 未完成，已终止", dbImportTimeout))
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			message := cfgBinLabel(engine) + " 导入退出码 " + strconv.Itoa(exitErr.ExitCode())
			if detail != "" {
				message += ": " + detail
			}
			return newOpError(ErrUpstream, message)
		}
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return newOpError(ErrUnsupported,
				"未找到 "+cfgBinLabel(engine)+" 客户端：安装数据库客户端后重试")
		}
		return newOpError(ErrInternal, "启动 "+cfgBinLabel(engine)+" 导入失败: "+err.Error())
	}
	return nil
}

// DatabaseStats 是一个库的可比对统计：表数 + 关键表行数。
//
// 行数用 COUNT(*) 精确统计（information_schema.table_rows 对 InnoDB 是估算值，
// 不能用于「恢复后回读比对」这种要求精确的场景）。
type DatabaseStats struct {
	// Tables 是用户表数量（不含视图）。
	Tables int `json:"tables"`
	// KeyTables 是体量最大的若干张表的精确行数（按表名字典序稳定输出）。
	KeyTables []TableRows `json:"key_tables"`
}

// TableRows 是一张表的精确行数。
type TableRows struct {
	Table string `json:"table"`
	Rows  int64  `json:"rows"`
}

// QueryDatabaseStats 采集一个库的可比对统计；库不存在时返回 E_NOTFOUND。
func QueryDatabaseStats(cfg EngineConfig, database string) (DatabaseStats, error) {
	engine, perr := NormalizeEngine(cfg.Engine)
	if perr != nil {
		return DatabaseStats{}, newOpError(ErrInvalid, perr.Message)
	}
	if _, perr := validateDatabaseName(database); perr != nil {
		return DatabaseStats{}, newOpError(ErrInvalid, perr.Message)
	}
	if perr := ValidateEngineConfig(cfg); perr != nil {
		return DatabaseStats{}, newOpError(ErrInvalid, perr.Message)
	}
	names, err := listTableNames(cfg, engine, database)
	if err != nil {
		return DatabaseStats{}, err
	}
	stats := DatabaseStats{Tables: len(names), KeyTables: []TableRows{}}
	limit := dbStatsKeyTables
	if len(names) < limit {
		limit = len(names)
	}
	for _, table := range names[:limit] {
		rows, err := countRows(cfg, engine, database, table)
		if err != nil {
			return DatabaseStats{}, err
		}
		stats.KeyTables = append(stats.KeyTables, TableRows{Table: table, Rows: rows})
	}
	return stats, nil
}

// listTableNames 返回库内用户表名（按名字排序，忽略视图）；库不存在返回 E_NOTFOUND。
func listTableNames(cfg EngineConfig, engine, database string) ([]string, error) {
	var query string
	if engine == EnginePostgres {
		query = "SELECT table_name FROM information_schema.tables " +
			"WHERE table_schema = 'public' AND table_type = 'BASE TABLE' ORDER BY table_name"
	} else {
		query = "SELECT table_name FROM information_schema.tables WHERE table_schema = '" +
			database + "' AND table_type = 'BASE TABLE' ORDER BY table_name"
	}
	out, err := runClient(cfg, engine, queryArgs(cfg, engine, database, query), dbQueryTimeout)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, 16)
	for _, line := range strings.Split(out, "\n") {
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}
		if _, perr := validateTableName(name); perr != nil {
			continue
		}
		names = append(names, name)
	}
	// MySQL：库不存在时 information_schema 返回 0 行，与「空库」无法区分，
	// 因此额外用一条 SCHEMATA 查询确认库存在（避免把「库没了」报成「0 张表」）。
	if engine != EnginePostgres && len(names) == 0 {
		existsQuery := "SELECT schema_name FROM information_schema.schemata WHERE schema_name = '" + database + "'"
		out, err := runClient(cfg, engine, queryArgs(cfg, engine, "", existsQuery), dbQueryTimeout)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(out) == "" {
			return nil, newOpError(ErrNotFound, "目标库不存在: "+database)
		}
	}
	return names, nil
}

// countRows 用 COUNT(*) 精确统计一张表的行数。
func countRows(cfg EngineConfig, engine, database, table string) (int64, error) {
	var query string
	if engine == EnginePostgres {
		query = `SELECT COUNT(*) FROM "public"."` + table + `"`
	} else {
		query = "SELECT COUNT(*) FROM `" + database + "`.`" + table + "`"
	}
	out, err := runClient(cfg, engine, queryArgs(cfg, engine, database, query), dbQueryTimeout)
	if err != nil {
		return 0, err
	}
	value := strings.TrimSpace(out)
	if index := strings.IndexByte(value, '\n'); index >= 0 {
		value = strings.TrimSpace(value[:index])
	}
	rows, convErr := strconv.ParseInt(value, 10, 64)
	if convErr != nil {
		return 0, newOpError(ErrUpstream, "统计表行数失败：无法解析 "+strconv.Quote(value))
	}
	return rows, nil
}

// validateTableName 校验表名：字母数字下划线美元连字符，≤64，不能以 - 开头。
func validateTableName(raw string) (string, *pluginapi.Error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", invalid("表名不能为空，请填写表名后重试")
	}
	if len(name) > 64 {
		return "", invalid("表名超过 64 字符上限，请缩短表名后重试")
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '$':
		case r == '-':
			if i == 0 {
				return "", invalid("表名不能以 - 开头，请换一个表名后重试")
			}
		default:
			return "", invalid("表名只允许字母、数字、下划线、美元符号与连字符，请改正后重试")
		}
	}
	return name, nil
}

// DatabaseExists 判定库是否存在（只读）。
func DatabaseExists(cfg EngineConfig, database string) (bool, error) {
	names, err := ListDatabases(cfg)
	if err != nil {
		return false, err
	}
	for _, name := range names {
		if name == database {
			return true, nil
		}
	}
	return false, nil
}
