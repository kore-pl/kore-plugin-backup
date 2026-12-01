package backupop

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// 还库与站点恢复的执行面（真实副作用全在这里；纯识别在 restore_db.go）。
//
// 还库顺序：预检 → 恢复前快照 → 逐库导入 → 回读比对；任何一库导入或回读失败，
// 用快照把**该库**恢复到恢复前状态（不是整机回滚），并如实标 rolled_back。
//
// 站点恢复顺序：解站点目录 → 调 site 受控通道重建/校验配置 → 回读站点状态与 HTTP。

// restoreDatabases 逐库还原并回读比对；失败时用恢复前快照回滚该库。
func restoreDatabases(spec RestoreSpec, data *RestoreData) {
	if spec.Snapshot {
		snapshot := takeRestoreSnapshot(spec, data)
		if snapshot.Error != "" {
			// 快照失败不进入导入阶段：没有回滚手段就不要覆盖生产库。
			for _, db := range spec.Databases {
				data.Databases = append(data.Databases, DatabaseRestoreResult{
					Database: restoreTargetName(db), Source: db.Source, Engine: db.Engine,
					OK:     false,
					Detail: "未执行：恢复前快照失败，已中止还库（没有回滚手段不覆盖现有库）。",
					Error:  snapshot.Error,
				})
			}
			data.Hint = "恢复前快照失败，已中止还库：" + snapshot.Error +
				"。怎么办：先确认备份目录可写、客户端可用，再重试；或显式传 snapshot=false 承担无快照风险。"
			return
		}
		data.Snapshot = &snapshot
	}
	staging, stagingErr := extractSQLStaging(spec)
	if stagingErr != nil {
		for _, db := range spec.Databases {
			data.Databases = append(data.Databases, DatabaseRestoreResult{
				Database: restoreTargetName(db), Source: db.Source, Engine: db.Engine,
				OK: false, Error: stagingErr.Error(),
				Detail: "未执行：解出备份内的数据库文件失败。",
			})
		}
		return
	}
	defer func() { _ = os.RemoveAll(staging) }()

	for index, db := range spec.Databases {
		data.Databases = append(data.Databases, restoreOneDatabase(spec, db, staging, data))
		if spec.Progress != nil {
			spec.Progress(restoreStageDatabase, index+1)
		}
	}
	failed := 0
	for _, item := range data.Databases {
		if !item.OK {
			failed++
		}
	}
	data.Steps = append(data.Steps, RestoreStep{
		Name: restoreStageDatabase, Label: "数据库恢复",
		OK:     failed == 0,
		Detail: fmt.Sprintf("还库 %d 个，成功 %d 个，失败 %d 个", len(data.Databases), len(data.Databases)-failed, failed),
	})
}

// restoreOneDatabase 还原单个库并做回读比对；失败尝试用快照回滚。
func restoreOneDatabase(spec RestoreSpec, db RestoreDatabase, staging string, data *RestoreData) DatabaseRestoreResult {
	target := restoreTargetName(db)
	result := DatabaseRestoreResult{
		Database: target, Source: db.Source, Engine: db.Engine,
		ExpectedTables: db.Tables, KeyTables: []TableRowsCheck{},
	}
	cfg := spec.engineConfig(db.Engine)
	// 1) 记录恢复前表数（仅当目标库已存在）。
	if db.Exists {
		before, err := QueryDatabaseStats(cfg, target)
		if err == nil {
			result.TablesBefore = before.Tables
		}
	}
	sqlPath := filepath.Join(staging, filepath.FromSlash(db.ArchivePath))
	if _, err := os.Stat(sqlPath); err != nil {
		result.Error = "备份内没有该库的导出文件：" + db.ArchivePath
		result.Detail = "导入未执行。"
		return result
	}
	// 2) 导入。
	if err := importFromFile(cfg, target, sqlPath); err != nil {
		result.Error = err.Error()
		result.Detail = "导入失败，数据库未完成恢复。"
		result.RollbackResult(spec, target, data)
		return result
	}
	result.Imported = true
	// 3) 回读：表数 + 关键表精确行数。
	after, err := QueryDatabaseStats(cfg, target)
	if err != nil {
		result.Error = "导入成功但回读失败：" + err.Error()
		result.Detail = "无法确认恢复结果（回读失败），按未通过处理。"
		result.RollbackResult(spec, target, data)
		return result
	}
	result.TablesAfter = after.Tables
	result.OK, result.RowsVerified, result.KeyTables = compareDatabaseStats(db, after)
	if result.OK {
		result.Detail = fmt.Sprintf("回读一致：%d 张表，%d 张关键表行数与备份元数据相符",
			after.Tables, len(result.KeyTables))
		if len(result.KeyTables) == 0 {
			result.Detail = fmt.Sprintf("回读一致：%d 张表（备份未记录表数/行数，仅比对了表数非空）", after.Tables)
		}
		return result
	}
	result.Detail = describeStatsMismatch(db, after, result.KeyTables)
	result.RollbackResult(spec, target, data)
	return result
}

// compareDatabaseStats 比对备份元数据与恢复后的实际统计。
//
// 判据：
//   - 备份记录了表数 → 必须相等；
//   - 备份记录了关键表行数 → 每张表必须相等（RowsVerified=true）；
//   - 备份没有记录（0.6.0 及更早）→ 只要求「表数非空」并如实标 RowsVerified=false。
func compareDatabaseStats(db RestoreDatabase, after DatabaseStats) (bool, bool, []TableRowsCheck) {
	checks := make([]TableRowsCheck, 0, len(db.KeyTables))
	if db.Tables == 0 && len(db.KeyTables) == 0 {
		// 备份没有元数据：只能确认「库里有表」，不能声称行数一致。
		return after.Tables > 0, false, checks
	}
	ok := true
	if db.Tables > 0 && after.Tables != db.Tables {
		ok = false
	}
	actual := make(map[string]int64, len(after.KeyTables))
	for _, row := range after.KeyTables {
		actual[row.Table] = row.Rows
	}
	for _, expected := range db.KeyTables {
		got := actual[expected.Table]
		matched := got == expected.Rows
		if !matched {
			ok = false
		}
		checks = append(checks, TableRowsCheck{
			Table: expected.Table, Expected: expected.Rows, Actual: got, OK: matched,
		})
	}
	return ok, true, checks
}

// describeStatsMismatch 用一句话说清差在哪。
func describeStatsMismatch(db RestoreDatabase, after DatabaseStats, checks []TableRowsCheck) string {
	parts := make([]string, 0, len(checks)+1)
	if db.Tables > 0 && after.Tables != db.Tables {
		parts = append(parts, fmt.Sprintf("表数 %d ≠ 备份 %d", after.Tables, db.Tables))
	}
	for _, check := range checks {
		if check.OK {
			continue
		}
		parts = append(parts, fmt.Sprintf("表 %s 行数 %d ≠ 备份 %d", check.Table, check.Actual, check.Expected))
	}
	if len(parts) == 0 {
		return "回读不一致（详见 key_tables）"
	}
	return "回读不一致：" + strings.Join(parts, "；") + "。怎么办：确认导入是否被权限/字符集中断，或从恢复前快照回滚后重试。"
}

// RollbackResult 在失败且存在快照时，用快照把目标库恢复到恢复前状态。
func (r *DatabaseRestoreResult) RollbackResult(spec RestoreSpec, target string, data *RestoreData) {
	if data.Snapshot == nil || data.Snapshot.ID == "" {
		return
	}
	if !data.Snapshot.covers(target) {
		return
	}
	snapshotPath, _, err := resolveArchive(spec.Dir, data.Snapshot.ID)
	if err != nil {
		data.RollbackReason = "快照包已不可读，未能回滚：" + err.Error()
		return
	}
	staging, err := os.MkdirTemp(spec.Dir, ".kore-rollback-*")
	if err != nil {
		data.RollbackReason = "创建回滚临时目录失败，未能回滚：" + err.Error()
		return
	}
	defer func() { _ = os.RemoveAll(staging) }()
	if err := extractOneSQL(snapshotPath, staging, target); err != nil {
		data.RollbackReason = "从快照解出 " + target + " 失败，未能回滚：" + err.Error()
		return
	}
	sqlPath := filepath.Join(staging, filepath.FromSlash(archiveRelFor(r.Engine, target)))
	cfg := spec.engineConfig(r.Engine)
	if err := importFromFile(cfg, target, sqlPath); err != nil {
		data.RollbackReason = "回滚导入失败：" + err.Error() + "；当前库可能处于半恢复状态，请人工核对。"
		return
	}
	data.RolledBack = true
	data.RollbackReason = "已用恢复前快照 " + data.Snapshot.ID + " 回滚库 " + target
}

// covers 判定快照是否覆盖某个库。
func (s SnapshotResult) covers(database string) bool {
	for _, name := range s.Databases {
		if name == database {
			return true
		}
	}
	return false
}

// takeRestoreSnapshot 在还库前把目标库当前状态导出成一份正常备份。
//
// 走与 backup.create 相同的执行路径（CreateSpec），因此快照本身可被 verify / list /
// restore 复用，也能在失败时按 id 回滚。
func takeRestoreSnapshot(spec RestoreSpec, data *RestoreData) SnapshotResult {
	started := time.Now()
	result := SnapshotResult{Databases: []string{}}
	var dbs []DBSpec
	for _, db := range spec.Databases {
		if !db.Exists {
			continue
		}
		dbs = append(dbs, DBSpec{Database: restoreTargetName(db), Engine: db.Engine})
		result.Databases = append(result.Databases, restoreTargetName(db))
	}
	if len(dbs) == 0 {
		// 目标库都还不存在：没有东西可快照，也不需要回滚。
		return result
	}
	name := restoreSnapshotArchiveID(restoreSnapshotName, time.Now())
	created, err := (realFS{}).Create(CreateSpec{
		Dir:         spec.Dir,
		Name:        name,
		Paths:       []string{},
		Compression: "gzip",
		Dimensions:  []string{DimensionDB},
		DBs:         dbs,
		DBConfig: MySQLConfig{Host: spec.DBConfig.Host, Port: spec.DBConfig.Port,
			User: spec.DBConfig.User, Password: spec.DBConfig.Password, DumpBin: spec.DBConfig.DumpBin},
		PGConfig: spec.PGConfig,
	})
	if err != nil {
		result.Error = err.Error()
		data.Steps = append(data.Steps, RestoreStep{
			Name: restoreStageSnapshot, Label: "恢复前快照", OK: false,
			DurationMS: elapsedMS(started), Detail: "快照失败：" + err.Error(),
		})
		return result
	}
	result.ID = created.ID
	result.SizeBytes = created.SizeBytes
	result.CreatedAt = created.CreatedAt
	data.Steps = append(data.Steps, RestoreStep{
		Name: restoreStageSnapshot, Label: "恢复前快照", OK: true,
		DurationMS: elapsedMS(started),
		Detail:     "已把 " + strings.Join(result.Databases, "、") + " 当前状态导出为 " + created.ID + "（可回滚）",
	})
	return result
}

// extractSQLStaging 把备份包里的 db/*.sql 解到一个临时目录，返回该目录。
//
// 只解 db/ 前缀下的条目：还库不需要（也不应该）把站点文件再解一遍。
func extractSQLStaging(spec RestoreSpec) (string, error) {
	archivePath, compression, err := resolveArchive(spec.Dir, spec.ID)
	if err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(filepath.Dir(spec.Dir), ".kore-restore-sql-*")
	if err != nil {
		staging, err = os.MkdirTemp(spec.Dir, ".kore-restore-sql-*")
		if err != nil {
			return "", newOpError(ErrInternal, "创建还库临时目录失败: "+err.Error())
		}
	}
	restored, _, err := extractArchiveFrom(archivePath, compression, staging, []string{dbArchiveDir})
	if err != nil {
		_ = os.RemoveAll(staging)
		return "", err
	}
	if restored == 0 {
		_ = os.RemoveAll(staging)
		return "", newOpError(ErrNotFound, "备份里没有 db/ 目录下的数据库导出")
	}
	return staging, nil
}

// extractOneSQL 从备份包里只解出某个库的导出文件到 staging。
func extractOneSQL(archivePath, staging, database string) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return newOpError(ErrInternal, "打开快照包失败: "+err.Error())
	}
	defer func() { _ = file.Close() }()
	compression := "none"
	if strings.HasSuffix(archivePath, ".tar.gz") {
		compression = "gzip"
	}
	_, _, err = extractArchiveFrom(archivePath, compression, staging, []string{
		archiveRelFor(EngineMySQL, database), archiveRelFor(EnginePostgres, database),
	})
	_ = file
	return err
}

// extractArchiveFrom 打开归档并按 filters 解到 staging（与 extractArchive 同一套安全校验）。
func extractArchiveFrom(archivePath, compression, staging string, filters []string) (int, []string, error) {
	file, err := os.Open(archivePath)
	if err != nil {
		return 0, nil, newOpError(ErrInternal, "打开备份包失败: "+err.Error())
	}
	defer func() { _ = file.Close() }()
	var reader io.Reader = file
	if compression == "gzip" {
		gz, err := gzip.NewReader(file)
		if err != nil {
			return 0, nil, newOpError(ErrInvalid, "备份包不是合法 gzip")
		}
		defer func() { _ = gz.Close() }()
		reader = gz
	}
	return extractArchive(tar.NewReader(reader), staging, filters)
}
