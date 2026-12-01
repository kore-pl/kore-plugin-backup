package backupop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// stubDB 是一个「数据库客户端」替身：同时扮演 mysqldump/pg_dump 与 mysql/psql。
//
// 为什么用替身而不是真库：本包的单测要覆盖「导入参数、回读比对、失败回滚」这三类
// 纯逻辑，必须能随意操纵「库里有多少表、每表多少行、导入是否失败」；真库跑这些
// 分支要么慢、要么做不到确定性。真库往返由 tests/e2e 的 docker 用例覆盖。
//
// 替身的状态全部落在一个目录里（路径写死在脚本里，因为生产侧只透传白名单环境变量）：
//
//	databases.txt  每行一个库名（SHOW DATABASES 的输出）
//	tables.txt     每行一张表（information_schema.tables 的输出）
//	count.txt      任意 COUNT(*) 查询都输出这个值（一行）
//	import.log     导入模式下把 stdin 落盘（证明「SQL 真的被送进客户端」）
type stubDB struct {
	dir  string
	bin  string
	errs string
}

// newStubDB 在临时目录里生成客户端替身脚本。
func newStubDB(t *testing.T, dir, name string) *stubDB {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("建替身目录: %v", err)
	}
	stub := &stubDB{dir: dir, bin: filepath.Join(dir, name), errs: filepath.Join(dir, "stderr.txt")}
	script := "#!/bin/sh\n" +
		"SD=" + shellQuote(dir) + "\n" +
		"ALL=\"$*\"\n" +
		"case \"$ALL\" in\n" +
		"  *\"SHOW DATABASES\"*) cat \"$SD/databases.txt\" 2>/dev/null; exit 0 ;;\n" +
		"  *\"pg_database\"*) cat \"$SD/databases.txt\" 2>/dev/null; exit 0 ;;\n" +
		"  *\"information_schema.tables\"*) cat \"$SD/tables.txt\" 2>/dev/null; exit 0 ;;\n" +
		"  *\"COUNT(\"*) cat \"$SD/count.txt\" 2>/dev/null; exit 0 ;;\n" +
		"  *\"information_schema.schemata\"*) cat \"$SD/databases.txt\" 2>/dev/null; exit 0 ;;\n" +
		"esac\n" +
		// 没有 -e 的调用是「导入」：把 stdin 与 argv 都落盘，便于断言。
		"printf '%s\\n' \"$@\" > \"$SD/import.args\"\n" +
		"cat > \"$SD/import.log\"\n" +
		"if [ -f \"$SD/import.exit\" ]; then exit \"$(cat \"$SD/import.exit\")\"; fi\n" +
		"exit 0\n"
	if err := os.WriteFile(stub.bin, []byte(script), 0o755); err != nil {
		t.Fatalf("写客户端替身: %v", err)
	}
	// mysqldump / pg_dump 只需要「输出一段 SQL」。
	dump := "#!/bin/sh\n" +
		"SD=" + shellQuote(dir) + "\n" +
		"printf '%s\\n' \"$@\" > \"$SD/dump.args\"\n" +
		"cat \"$SD/dump.sql\" 2>/dev/null || printf 'CREATE TABLE t (id int);\\n'\n" +
		"if [ -f \"$SD/dump.exit\" ]; then exit \"$(cat \"$SD/dump.exit\")\"; fi\n" +
		"exit 0\n"
	dumpBin := filepath.Join(dir, "mysqldump")
	if strings.Contains(name, "psql") {
		dumpBin = filepath.Join(dir, "pg_dump")
	}
	if err := os.WriteFile(dumpBin, []byte(dump), 0o755); err != nil {
		t.Fatalf("写导出替身: %v", err)
	}
	stub.writeFile("databases.txt", "")
	stub.writeFile("tables.txt", "orders\nusers\n")
	stub.writeFile("count.txt", "7\n")
	return stub
}

// writeFile 覆盖替身状态文件。
func (s *stubDB) writeFile(name, content string) {
	_ = os.WriteFile(filepath.Join(s.dir, name), []byte(content), 0o600)
}

// readFile 读替身落盘的结果。
func (s *stubDB) readFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.dir, name))
	if err != nil {
		return ""
	}
	return string(data)
}

// existing 返回指向替身的连接配置（连接信息只用于构造 argv，不会真的连）。
func (s *stubDB) mysqlOptions(workspace, backupDir string) Options {
	return Options{
		Dir:        backupDir,
		AllowRoots: []string{workspace},
		DB: MySQLConfig{
			Host: "127.0.0.1", Port: 3306, User: "kore", Password: "s3cr3t", DumpBin: filepath.Join(s.dir, "mysqldump"),
		},
		PG: EngineConfig{
			Engine: EnginePostgres, Host: "127.0.0.1", Port: 5432, User: "kore", Password: "pgsecret",
			DumpBin: filepath.Join(s.dir, "pg_dump"), ClientBin: s.bin,
		},
	}
}

// createDBBackup 用替身造一份「只含数据库」的备份，返回其 id。
func createDBBackup(t *testing.T, opts Options, database string, engine string) string {
	t.Helper()
	params := `{"name":"dbsnap","dimensions":["db"],"db":{"database":"` + database + `"`
	if engine != "" {
		params += `,"engine":"` + engine + `"`
	}
	params += `}}`
	raw, perr := Call("backup.create", json.RawMessage(params), opts, nil)
	if perr != nil {
		t.Fatalf("create db 备份失败: %v", perr)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("解析 create: %v", err)
	}
	if created.ID == "" {
		t.Fatalf("create 未返回 id: %s", raw)
	}
	return created.ID
}

// TestRestorePlanIdentifiesDatabase 校验 plan_only 能识别出可还的库与备份侧统计。
func TestRestorePlanIdentifiesDatabase(t *testing.T) {
	workspace := t.TempDir()
	stub := newStubDB(t, filepath.Join(workspace, "stub"), "mysql")
	opts := stub.mysqlOptions(workspace, filepath.Join(workspace, "backups"))
	id := createDBBackup(t, opts, "shop", "")

	raw, perr := Call("backup.restore", json.RawMessage(`{"id":"`+id+`","plan_only":true}`), opts, nil)
	if perr != nil {
		t.Fatalf("plan_only 失败: %v", perr)
	}
	var plan RestorePlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatalf("解析 plan: %v", err)
	}
	if len(plan.Databases) != 1 {
		t.Fatalf("应识别出 1 个库，实际 %+v", plan.Databases)
	}
	db := plan.Databases[0]
	if db.Source != "shop" || db.Engine != EngineMySQL {
		t.Fatalf("库识别不对: %+v", db)
	}
	if db.ArchivePath != "db/shop.sql" {
		t.Fatalf("归档内路径不对: %q", db.ArchivePath)
	}
	if db.Tables != 2 {
		t.Fatalf("备份侧表数=%d，期望 2（替身 tables.txt 两行）", db.Tables)
	}
	if len(db.KeyTables) != 2 || db.KeyTables[0].Rows != 7 {
		t.Fatalf("备份侧关键表行数不对: %+v", db.KeyTables)
	}
}

// TestRestoreDatabaseRequiresTwoLevelConfirm 校验两级确认：短语 + 覆盖确认。
func TestRestoreDatabaseRequiresTwoLevelConfirm(t *testing.T) {
	workspace := t.TempDir()
	stub := newStubDB(t, filepath.Join(workspace, "stub"), "mysql")
	opts := stub.mysqlOptions(workspace, filepath.Join(workspace, "backups"))
	id := createDBBackup(t, opts, "shop", "")

	// 目标库已存在 → 第二级确认必须显式给出。
	stub.writeFile("databases.txt", "shop\n")
	_, perr := Call("backup.restore", json.RawMessage(`{"id":"`+id+`","databases":[{"source":"shop"}]}`), opts, nil)
	if perr == nil || perr.Code != pluginapi.E_CONFLICT {
		t.Fatalf("缺 confirm 应 E_CONFLICT，得到 %v", perr)
	}
	if !strings.Contains(perr.Message, "RESTORE "+id) {
		t.Fatalf("错误未给出应输入的确认短语: %q", perr.Message)
	}
	// 有短语但仍未确认覆盖 → 仍拒绝，且说明会覆盖什么。
	_, perr = Call("backup.restore", json.RawMessage(
		`{"id":"`+id+`","databases":[{"source":"shop"}],"confirm":"RESTORE `+id+`"}`), opts, nil)
	if perr == nil || perr.Code != pluginapi.E_CONFLICT {
		t.Fatalf("未确认覆盖应 E_CONFLICT，得到 %v", perr)
	}
	if !strings.Contains(perr.Message, "acknowledge_overwrite") || !strings.Contains(perr.Message, "库 shop") {
		t.Fatalf("错误未说明要确认什么: %q", perr.Message)
	}
	if stub.readFile(t, "import.log") != "" {
		t.Fatal("被拒绝的请求不得产生任何导入")
	}
}

// TestRestoreDatabaseRoundTripVerifies 校验还库 + 回读一致 + 恢复前快照。
func TestRestoreDatabaseRoundTripVerifies(t *testing.T) {
	workspace := t.TempDir()
	stub := newStubDB(t, filepath.Join(workspace, "stub"), "mysql")
	opts := stub.mysqlOptions(workspace, filepath.Join(workspace, "backups"))
	id := createDBBackup(t, opts, "shop", "")
	// 恢复前目标库已存在（走快照路径）。
	stub.writeFile("databases.txt", "shop\n")

	raw, perr := Call("backup.restore", json.RawMessage(
		`{"id":"`+id+`","databases":[{"source":"shop"}],"confirm":"RESTORE `+id+
			`","acknowledge_overwrite":true}`), opts, nil)
	if perr != nil {
		t.Fatalf("还库失败: %v", perr)
	}
	var data RestoreData
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("解析 restore: %v", err)
	}
	if len(data.Databases) != 1 {
		t.Fatalf("应返回 1 个库结果，实际 %+v", data.Databases)
	}
	result := data.Databases[0]
	if !result.OK || !result.Imported {
		t.Fatalf("还库应成功: %+v", result)
	}
	if !result.RowsVerified || len(result.KeyTables) != 2 {
		t.Fatalf("应完成行数比对: %+v", result)
	}
	for _, check := range result.KeyTables {
		if !check.OK || check.Expected != 7 || check.Actual != 7 {
			t.Fatalf("行数比对不对: %+v", check)
		}
	}
	if data.Snapshot == nil || data.Snapshot.ID == "" {
		t.Fatalf("应生成恢复前快照: %+v", data.Snapshot)
	}
	if !strings.Contains(data.Snapshot.ID, restoreSnapshotName) {
		t.Fatalf("快照 id 应带 %q 前缀: %q", restoreSnapshotName, data.Snapshot.ID)
	}
	// 快照必须是可复用的正常备份（list 能看到）。
	backups, err := (realFS{}).List(opts.Dir)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	found := false
	for _, item := range backups {
		if item.ID == data.Snapshot.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("快照未落成可恢复的备份: %+v", backups)
	}
	if len(data.Steps) < 2 {
		t.Fatalf("应记录快照与导入阶段: %+v", data.Steps)
	}
	// 导入的正是备份里的 SQL，且密码没有出现在 argv。
	if !strings.Contains(stub.readFile(t, "import.log"), "CREATE TABLE") {
		t.Fatalf("导入内容不对: %q", stub.readFile(t, "import.log"))
	}
	if strings.Contains(stub.readFile(t, "import.args"), "s3cr3t") {
		t.Fatalf("导入 argv 出现密码: %q", stub.readFile(t, "import.args"))
	}
	if !strings.Contains(stub.readFile(t, "import.args"), "shop") {
		t.Fatalf("导入 argv 缺少目标库: %q", stub.readFile(t, "import.args"))
	}
}

// TestRestoreDatabaseVerificationMismatchRollsBack 校验回读不一致 → 失败 + 快照回滚。
func TestRestoreDatabaseVerificationMismatchRollsBack(t *testing.T) {
	workspace := t.TempDir()
	stub := newStubDB(t, filepath.Join(workspace, "stub"), "mysql")
	opts := stub.mysqlOptions(workspace, filepath.Join(workspace, "backups"))
	id := createDBBackup(t, opts, "shop", "")
	stub.writeFile("databases.txt", "shop\n")

	// 让替身在「创建快照」之后把行数改成 3：模拟「导入成功但数据不完整」。
	// 快照自身也跑一次 dump（不查统计），因此这里只影响恢复后的回读。
	stop := make(chan struct{})
	defer close(stop)

	// 用 import.exit 之外的钩子：快照创建完成后由测试改状态不可行（同一调用内），
	// 因此改用「导入时把 count.txt 改小」的替身：给导入脚本追加副作用。
	appendImportSideEffect(t, stub, "printf '3\\n' > "+shellQuote(filepath.Join(stub.dir, "count.txt")))

	raw, perr := Call("backup.restore", json.RawMessage(
		`{"id":"`+id+`","databases":[{"source":"shop"}],"confirm":"RESTORE `+id+
			`","acknowledge_overwrite":true}`), opts, nil)
	if perr != nil {
		t.Fatalf("还库请求本身不应返回协议错误（结果里带失败明细）: %v", perr)
	}
	var data RestoreData
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("解析: %v", err)
	}
	result := data.Databases[0]
	if result.OK {
		t.Fatalf("回读不一致时必须判失败: %+v", result)
	}
	if !strings.Contains(result.Detail, "行数") {
		t.Fatalf("失败明细应说清差在哪: %q", result.Detail)
	}
	if data.Snapshot == nil || data.Snapshot.ID == "" {
		t.Fatal("失败场景也必须有快照")
	}
	if !data.RolledBack {
		t.Fatalf("应已用快照回滚: rolled_back=%v reason=%q", data.RolledBack, data.RollbackReason)
	}
	if data.Hint == "" {
		t.Fatal("失败必须给可执行的下一步")
	}
}

// appendImportSideEffect 在替身脚本的导入分支里追加一段副作用。
func appendImportSideEffect(t *testing.T, stub *stubDB, line string) {
	t.Helper()
	data, err := os.ReadFile(stub.bin)
	if err != nil {
		t.Fatalf("读替身脚本: %v", err)
	}
	updated := strings.Replace(string(data), "cat > \"$SD/import.log\"", "cat > \"$SD/import.log\"\n"+line, 1)
	if updated == string(data) {
		t.Fatal("替身脚本没有导入分支，副作用注入失败")
	}
	if err := os.WriteFile(stub.bin, []byte(updated), 0o755); err != nil {
		t.Fatalf("写回替身脚本: %v", err)
	}
}

// TestRestoreDatabaseSnapshotFailureAborts 校验快照失败时中止还库（不覆盖生产库）。
func TestRestoreDatabaseSnapshotFailureAborts(t *testing.T) {
	workspace := t.TempDir()
	stub := newStubDB(t, filepath.Join(workspace, "stub"), "mysql")
	opts := stub.mysqlOptions(workspace, filepath.Join(workspace, "backups"))
	id := createDBBackup(t, opts, "shop", "")
	stub.writeFile("databases.txt", "shop\n")
	// 让导出客户端在快照阶段失败。
	stub.writeFile("dump.exit", "2\n")

	raw, perr := Call("backup.restore", json.RawMessage(
		`{"id":"`+id+`","databases":[{"source":"shop"}],"confirm":"RESTORE `+id+
			`","acknowledge_overwrite":true}`), opts, nil)
	if perr != nil {
		t.Fatalf("请求本身不应协议失败: %v", perr)
	}
	var data RestoreData
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("解析: %v", err)
	}
	result := data.Databases[0]
	if result.OK || result.Imported {
		t.Fatalf("快照失败时不得导入: %+v", result)
	}
	if !strings.Contains(result.Detail, "快照") {
		t.Fatalf("应说明因快照失败而中止: %q", result.Detail)
	}
	if stub.readFile(t, "import.log") != "" {
		t.Fatal("快照失败后不得执行任何导入")
	}
	if !strings.Contains(data.Hint, "snapshot=false") {
		t.Fatalf("应给出「显式承担无快照风险」的下一步: %q", data.Hint)
	}
}

// TestRestoreDatabaseLegacyBackupNoMeta 校验老备份（无 meta）如实标「未比对行数」。
func TestRestoreDatabaseLegacyBackupNoMeta(t *testing.T) {
	workspace := t.TempDir()
	stub := newStubDB(t, filepath.Join(workspace, "stub"), "mysql")
	opts := stub.mysqlOptions(workspace, filepath.Join(workspace, "backups"))
	id := createDBBackup(t, opts, "shop", "")
	// 删掉 meta 与 sha sidecar：模拟 0.6.0 之前没有元数据的包。
	for _, ext := range []string{".meta.json", ".sha256"} {
		archivePath, _, err := resolveArchive(opts.Dir, id)
		if err != nil {
			t.Fatalf("定位归档: %v", err)
		}
		if err := os.Remove(archivePath + ext); err != nil {
			t.Fatalf("删 sidecar: %v", err)
		}
	}
	stub.writeFile("databases.txt", "")

	raw, perr := Call("backup.restore", json.RawMessage(
		`{"id":"`+id+`","databases":[{"source":"shop"}],"confirm":"RESTORE `+id+`"}`), opts, nil)
	if perr != nil {
		t.Fatalf("还库失败: %v", perr)
	}
	var data RestoreData
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("解析: %v", err)
	}
	result := data.Databases[0]
	if !result.OK {
		t.Fatalf("老备份仍应能还库成功: %+v", result)
	}
	if result.RowsVerified {
		t.Fatal("备份没有元数据时不得声称行数比对通过")
	}
	if len(result.KeyTables) != 0 {
		t.Fatalf("无元数据时不应伪造比对项: %+v", result.KeyTables)
	}
	if !strings.Contains(result.Detail, "未记录") {
		t.Fatalf("应如实说明备份未记录行数: %q", result.Detail)
	}
}

// TestRestoreDatabaseUnknownSource 校验请求备份里没有的库时明确拒绝。
func TestRestoreDatabaseUnknownSource(t *testing.T) {
	workspace := t.TempDir()
	stub := newStubDB(t, filepath.Join(workspace, "stub"), "mysql")
	opts := stub.mysqlOptions(workspace, filepath.Join(workspace, "backups"))
	id := createDBBackup(t, opts, "shop", "")

	_, perr := Call("backup.restore", json.RawMessage(
		`{"id":"`+id+`","databases":[{"source":"other"}],"confirm":"RESTORE `+id+`"}`), opts, nil)
	if perr == nil || perr.Code != pluginapi.E_NOTFOUND {
		t.Fatalf("未知库应 E_NOTFOUND，得到 %v", perr)
	}
	if !strings.Contains(perr.Message, "plan_only") {
		t.Fatalf("应指向「先看可恢复清单」的下一步: %q", perr.Message)
	}
}

// TestRestoreDatabaseToDifferentTarget 校验 source → target 改库名还库。
func TestRestoreDatabaseToDifferentTarget(t *testing.T) {
	workspace := t.TempDir()
	stub := newStubDB(t, filepath.Join(workspace, "stub"), "mysql")
	opts := stub.mysqlOptions(workspace, filepath.Join(workspace, "backups"))
	id := createDBBackup(t, opts, "shop", "")
	stub.writeFile("databases.txt", "")

	raw, perr := Call("backup.restore", json.RawMessage(
		`{"id":"`+id+`","databases":[{"source":"shop","target":"shop_copy"}],"confirm":"RESTORE `+id+`"}`), opts, nil)
	if perr != nil {
		t.Fatalf("改库名还库失败: %v", perr)
	}
	var data RestoreData
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if data.Databases[0].Database != "shop_copy" {
		t.Fatalf("目标库名不对: %+v", data.Databases[0])
	}
	if !strings.Contains(stub.readFile(t, "import.args"), "shop_copy") {
		t.Fatalf("导入应指向新库名: %q", stub.readFile(t, "import.args"))
	}
}

// TestRestoreFileOnlyBackwardCompatible 校验老的纯文件恢复契约不变（不需要 confirm）。
func TestRestoreFileOnlyBackwardCompatible(t *testing.T) {
	workspace := t.TempDir()
	source := filepath.Join(workspace, "src")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatalf("建源目录: %v", err)
	}
	if err := os.WriteFile(filepath.Join(source, "a.txt"), []byte("kore"), 0o644); err != nil {
		t.Fatalf("写源文件: %v", err)
	}
	opts := Options{Dir: filepath.Join(workspace, "backups"), AllowRoots: []string{workspace}}
	raw, perr := Call("backup.create",
		json.RawMessage(`{"name":"files","paths":[`+jsonQuote(source)+`]}`), opts, nil)
	if perr != nil {
		t.Fatalf("create: %v", perr)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("解析: %v", err)
	}
	target := filepath.Join(workspace, "dst")
	restoreRaw, perr := Call("backup.restore",
		json.RawMessage(`{"id":"`+created.ID+`","target_dir":`+jsonQuote(target)+`}`), opts, nil)
	if perr != nil {
		t.Fatalf("纯文件恢复不应要求 confirm：%v", perr)
	}
	var data RestoreData
	if err := json.Unmarshal(restoreRaw, &data); err != nil {
		t.Fatalf("解析 restore: %v", err)
	}
	if data.RestoredEntries == 0 {
		t.Fatal("未恢复任何条目")
	}
	if len(data.Databases) != 0 || len(data.Sites) != 0 {
		t.Fatalf("纯文件恢复不应带库/站点结果: %+v", data)
	}
}

// TestRestorePostgresEngine 校验 PostgreSQL 维度：归档后缀、psql 导入、密码走 PGPASSWORD。
func TestRestorePostgresEngine(t *testing.T) {
	workspace := t.TempDir()
	stub := newStubDB(t, filepath.Join(workspace, "stub"), "psql")
	opts := stub.mysqlOptions(workspace, filepath.Join(workspace, "backups"))
	id := createDBBackup(t, opts, "analytics", EnginePostgres)

	raw, perr := Call("backup.restore", json.RawMessage(`{"id":"`+id+`","plan_only":true}`), opts, nil)
	if perr != nil {
		t.Fatalf("plan: %v", perr)
	}
	var plan RestorePlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if len(plan.Databases) != 1 || plan.Databases[0].Engine != EnginePostgres {
		t.Fatalf("PG 库识别不对: %+v", plan.Databases)
	}
	if plan.Databases[0].ArchivePath != "db/analytics.pg.sql" {
		t.Fatalf("PG 归档路径不对: %q", plan.Databases[0].ArchivePath)
	}
	restoreRaw, perr := Call("backup.restore", json.RawMessage(
		`{"id":"`+id+`","databases":[{"source":"analytics"}],"confirm":"RESTORE `+id+`"}`), opts, nil)
	if perr != nil {
		t.Fatalf("PG 还库失败: %v", perr)
	}
	var data RestoreData
	if err := json.Unmarshal(restoreRaw, &data); err != nil {
		t.Fatalf("解析 restore: %v", err)
	}
	if !data.Databases[0].OK {
		t.Fatalf("PG 还库应成功: %+v", data.Databases[0])
	}
	args := stub.readFile(t, "import.args")
	if strings.Contains(args, "pgsecret") {
		t.Fatalf("导入 argv 出现密码: %q", args)
	}
	if !strings.Contains(args, "--dbname") || !strings.Contains(args, "analytics") {
		t.Fatalf("psql 参数应含 --dbname 与库名: %q", args)
	}
}

// TestArchiveRelFor 校验归档内路径命名（恢复侧按它判定引擎）。
func TestArchiveRelFor(t *testing.T) {
	if got := archiveRelFor(EngineMySQL, "shop"); got != "db/shop.sql" {
		t.Fatalf("MySQL 归档路径=%q", got)
	}
	if got := archiveRelFor(EnginePostgres, "shop"); got != "db/shop.pg.sql" {
		t.Fatalf("PostgreSQL 归档路径=%q", got)
	}
	if _, engine, ok := parseArchiveSQL("shop.pg.sql"); !ok || engine != EnginePostgres {
		t.Fatalf("解析 PG 文件名失败: ok=%v engine=%q", ok, engine)
	}
	if name, engine, ok := parseArchiveSQL("shop.sql"); !ok || engine != EngineMySQL || name != "shop" {
		t.Fatalf("解析 MySQL 文件名失败: %q %q %v", name, engine, ok)
	}
	if _, _, ok := parseArchiveSQL("../evil.sql"); ok {
		t.Fatal("非法库名不应被接受")
	}
}

// TestCompareDatabaseStats 校验回读比对的三条判据。
func TestCompareDatabaseStats(t *testing.T) {
	// 备份有完整元数据且一致 → 通过。
	ok, verified, checks := compareDatabaseStats(
		RestoreDatabase{Tables: 2, KeyTables: []TableRows{{Table: "users", Rows: 7}}},
		DatabaseStats{Tables: 2, KeyTables: []TableRows{{Table: "users", Rows: 7}}})
	if !ok || !verified || len(checks) != 1 || !checks[0].OK {
		t.Fatalf("一致时应通过: ok=%v verified=%v checks=%+v", ok, verified, checks)
	}
	// 表数不一致 → 失败。
	ok, _, _ = compareDatabaseStats(
		RestoreDatabase{Tables: 3},
		DatabaseStats{Tables: 2, KeyTables: []TableRows{}})
	if ok {
		t.Fatal("表数不一致必须判失败")
	}
	// 行数不一致 → 失败且 checks 记录实际值。
	ok, verified, checks = compareDatabaseStats(
		RestoreDatabase{Tables: 2, KeyTables: []TableRows{{Table: "users", Rows: 7}}},
		DatabaseStats{Tables: 2, KeyTables: []TableRows{{Table: "users", Rows: 3}}})
	if ok || !verified || checks[0].Actual != 3 || checks[0].OK {
		t.Fatalf("行数不一致必须判失败: ok=%v checks=%+v", ok, checks)
	}
	// 无元数据 → 只要求有表，且 verified=false。
	ok, verified, checks = compareDatabaseStats(
		RestoreDatabase{}, DatabaseStats{Tables: 2, KeyTables: []TableRows{}})
	if !ok || verified || len(checks) != 0 {
		t.Fatalf("无元数据应 ok=true/verified=false: ok=%v verified=%v", ok, verified)
	}
}

// jsonQuote 把路径编码成 JSON 字符串（用例里拼 params 用）。
func jsonQuote(raw string) string {
	data, _ := json.Marshal(raw)
	return string(data)
}

// TestRestorePlanJSONKeysAreSnakeCase 是回归门禁：plan_only 的响应键必须是下划线风格。
//
// 为什么单独立一条：RestoreDatabase / RestoreSite 这两个结构既是内部计划，又是
// plan_only 的**响应体**。漏 json tag 时它们会输出 Source/ArchivePath 这类大写键，
// 后端自测全绿、前端读不到值（曾真实发生）。这里直接断言序列化后的键集合。
func TestRestorePlanJSONKeysAreSnakeCase(t *testing.T) {
	workspace := t.TempDir()
	stub := newStubDB(t, filepath.Join(workspace, "stub"), "mysql")
	opts := stub.mysqlOptions(workspace, filepath.Join(workspace, "backups"))
	id := createDBBackup(t, opts, "shop", "")
	raw, perr := Call("backup.restore", json.RawMessage(`{"id":"`+id+`","plan_only":true}`), opts, nil)
	if perr != nil {
		t.Fatalf("plan: %v", perr)
	}
	var envelope struct {
		Databases []map[string]json.RawMessage `json:"databases"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if len(envelope.Databases) != 1 {
		t.Fatalf("应返回 1 个库: %s", raw)
	}
	// 前端依赖的键（少一个就等于界面上少一块信息）。
	for _, key := range []string{"source", "target", "engine", "archive_path", "exists", "tables", "key_tables"} {
		if _, ok := envelope.Databases[0][key]; !ok {
			t.Fatalf("plan 的 databases 项缺少键 %q（实际键：%s）", key, keysOf(envelope.Databases[0]))
		}
	}
	// 反向断言：不得出现 Go 字段名式的大写键。
	for _, bad := range []string{"Source", "Target", "Engine", "ArchivePath", "Exists", "KeyTables"} {
		if _, ok := envelope.Databases[0][bad]; ok {
			t.Fatalf("plan 的 databases 项出现未加 json tag 的键 %q", bad)
		}
	}
}

// keysOf 返回一个 JSON 对象的键集合（错误信息里用）。
func keysOf(m map[string]json.RawMessage) string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}
