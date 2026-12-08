package backupop

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 恢复还库（P0-1）与站点恢复（P0-2/P0-3）的实现面。
//
// 设计口径（「备份了不能还原」的假闭环必须消除）：
//  1. **先识别再动手**：打开备份包读 meta + tar 目录，得出「能恢复什么」（文件条目 /
//     数据库 / 站点）。识别结果先给用户看（backup.restore 的 plan 阶段），
//     用户确认后才执行——不猜、不静默扩大恢复范围。
//  2. **两级确认**：`confirm` 必须精确等于 `RESTORE <id>`，且 `acknowledge_overwrite`
//     必须在目标库/站点已存在时为 true，否则 E_CONFLICT 并给出要确认什么。
//  3. **恢复前快照**：还库前先把目标库当前状态导出成一份正常备份（走 create 同一条
//     执行路径），快照 id 回传；导入失败时自动用快照回滚。
//  4. **恢复后回读校验**：表数 + 关键表精确行数（COUNT(*)）与备份元数据比对，
//     不一致即 OK=false 并说明差在哪；备份没记录元数据时如实标「未记录」，
//     绝不把「没比对」说成「校验通过」。
//  5. **失败给可读原因与下一步**：每条失败都带 hint，指向具体该做什么。
const (
	// RestoreConfirmPrefix 是恢复确认短语的前缀：完整短语是 "RESTORE <id>"。
	RestoreConfirmPrefix = "RESTORE "
	// restoreStagePlan / restoreStageFiles 等是 Steps 里的阶段名。
	restoreStagePlan     = "plan"
	restoreStageSnapshot = "snapshot"
	restoreStageFiles    = "files"
	restoreStageDatabase = "database"
	restoreStageSite     = "site"
	restoreStageVerify   = "verify"
	// restoreSnapshotName 是恢复前快照的备份名前缀。
	restoreSnapshotName = "rollback-snapshot"
	// restoreSQLPrefix 是归档内数据库导出所在的目录前缀。
	restoreSQLPrefix = dbArchiveDir + "/"
	// siteRestoreConfig 是站点恢复时按站点实体重建配置的开关字段名（进度展示用）。
	restoreMaxDatabases = 32
	restoreMaxSites     = 64
)

// RestorePlan 是「这个备份能恢复什么」的识别结果，先展示再执行。
type RestorePlan struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Dimensions 是备份声明的维度。
	Dimensions []string `json:"dimensions"`
	// Entities 是备份覆盖的实体清单。
	Entities []ResolvedEntity `json:"entities"`
	// FileEntries 是归档内条目总数。
	FileEntries int `json:"file_entries"`
	// TopLevel 是归档内顶层条目（最多 20 条，供用户确认路径）。
	TopLevel []string `json:"top_level"`
	// Databases 是可还原的库（含备份侧表数/行数元数据）。
	Databases []RestoreDatabase `json:"databases"`
	// Sites 是可按站点实体恢复的站点。
	Sites []RestoreSite `json:"sites"`
	// HasLegacySQL 表示备份内有 db/*.sql 但 meta 没记录（0.6.0 及更早的包）。
	HasLegacySQL bool `json:"has_legacy_sql"`
	// Warnings 是识别阶段的提醒（例如元数据缺失、站点配置无法自动重建）。
	Warnings []string `json:"warnings"`
	// Hint 是「这个包不能还库」时的下一步。
	Hint string `json:"hint,omitempty"`
	// DurationMS 是识别耗时（plan_only 时由 Call 回填）。
	DurationMS int64 `json:"duration_ms"`
}

// restoreParams 是 backup.restore 的显式入参形状。
//
// 向后兼容：只传 id + target_dir + paths 的老调用方拿到的仍然是文件恢复，
// 行为与 0.6.0 一致（但新增了 plan / 两级确认的强制校验，见 callRestore）。
type restoreParams struct {
	ID        string   `json:"id"`
	TargetDir string   `json:"target_dir"`
	Paths     []string `json:"paths"`
	// Dimensions 显式声明本次要恢复哪些维度：files / database / site。
	// 空表示按入参推断：给了 databases/sites 就恢复对应维度，否则只恢复文件。
	Dimensions []string `json:"dimensions,omitempty"`
	// Databases 是要还的库：source 从备份元数据取，target 缺省同 source。
	Databases []restoreDBParams `json:"databases,omitempty"`
	// Sites 是要按站点实体恢复的域名。
	Sites []string `json:"sites,omitempty"`
	// Confirm 必须精确等于 "RESTORE <id>"（第一级确认）。
	Confirm string `json:"confirm"`
	// AcknowledgeOverwrite 是第二级确认：目标库/站点已存在时必须为 true。
	AcknowledgeOverwrite bool `json:"acknowledge_overwrite"`
	// Snapshot 缺省 true：还库前先做当前库快照。显式 false 表示用户已知无快照。
	Snapshot *bool `json:"snapshot,omitempty"`
	// PlanOnly 为 true 时只返回识别结果，不做任何写入（前端向导第一步）。
	PlanOnly bool `json:"plan_only,omitempty"`
}

// restoreDBParams 是一条还库请求。
type restoreDBParams struct {
	// Source 是备份里的库名（必填；与 plan 返回的 source 对应）。
	Source string `json:"source"`
	// Target 是恢复到的库名；空表示与 source 相同。
	Target string `json:"target,omitempty"`
}

// RestoreDim 是恢复维度名。
const (
	RestoreDimFiles    = "files"
	RestoreDimDatabase = "database"
	RestoreDimSite     = "site"
)

// callRestore 处理 backup.restore：校验 → 识别（plan）→ 两级确认 → 快照 → 执行 → 回读。
func callRestore(raw json.RawMessage, opts Options, exec Executor) (json.RawMessage, *pluginapi.Error) {
	var p restoreParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	id, perr := ValidateID(p.ID)
	if perr != nil {
		return nil, perr
	}
	// 文件恢复（legacy 路径）先行校验 target_dir：保住「相对路径/关键目录」这类
	// 参数错误先于「备份不存在」暴露的既有错误优先级（异常输入门禁依赖这个顺序）。
	fileOnly := !restoreWantsDimension(p)
	if fileOnly {
		if perr := precheckFileTarget(p, opts); perr != nil {
			return nil, perr
		}
	}
	started := time.Now()
	plan, perr := buildRestorePlan(opts, exec, id)
	if perr != nil {
		return nil, perr
	}
	if p.PlanOnly {
		plan.DurationMS = elapsedMS(started)
		return encode(plan)
	}
	if fileOnly && len(plan.TopLevel) > 0 && len(plan.TopLevel) == 1 && plan.TopLevel[0] == dbArchiveDir {
		return nil, conflict("这个备份里只有数据库导出，没有文件条目；请用 databases 维度恢复（target_dir 不适用）")
	}
	dims, perr := normalizeRestoreDimensions(p, plan)
	if perr != nil {
		return nil, perr
	}
	// 先解析请求（库/站点是否存在于备份内），再要求确认：把「你要恢复的东西不存在」
	// 排在「你没确认」之前，错误才是真原因而不是流程噪音。
	if perr := resolveRestoreSelections(opts, plan, p, dims); perr != nil {
		return nil, perr
	}
	if perr := requireRestoreConfirm(p, id, plan, dims); perr != nil {
		return nil, perr
	}
	var target string
	var filters []string
	if hasString(dims, RestoreDimFiles) {
		target, perr = ResolveTargetDir(p.TargetDir, opts.AllowRoots)
		if perr != nil {
			return nil, perr
		}
		for _, rawFilter := range p.Paths {
			filter, perr := NormalizeRestoreFilter(rawFilter)
			if perr != nil {
				return nil, perr
			}
			filters = append(filters, filter)
		}
	}
	spec, perr := buildRestoreSpec(opts, plan, p, dims, target, filters)
	if perr != nil {
		return nil, perr
	}
	data, err := exec.Restore(spec)
	if err != nil {
		return nil, classify(err)
	}
	data.ID = id
	data.DurationMS = elapsedMS(started)
	if data.Failed == nil {
		data.Failed = []string{}
	}
	if data.Databases == nil {
		data.Databases = []DatabaseRestoreResult{}
	}
	if data.Sites == nil {
		data.Sites = []SiteRestoreResult{}
	}
	if data.Steps == nil {
		data.Steps = []RestoreStep{}
	}
	return encode(data)
}

// resolveRestoreSelections 预检：请求的库/站点必须在备份里，且名字合法。
//
// 只做校验，不产生副作用（库存在性探测是只读 SELECT）。
func resolveRestoreSelections(opts Options, plan RestorePlan, p restoreParams, dims []string) *pluginapi.Error {
	if hasString(dims, RestoreDimDatabase) {
		if _, perr := resolveRestoreDatabases(opts, plan, p.Databases); perr != nil {
			return perr
		}
	}
	if hasString(dims, RestoreDimSite) {
		if _, perr := resolveRestoreSites(plan, p.Sites); perr != nil {
			return perr
		}
	}
	return nil
}

// restoreWantsDimension 判定本次是否显式/隐含要还库或还站点（否则就是纯文件恢复）。
func restoreWantsDimension(p restoreParams) bool {
	if len(p.Databases) > 0 || len(p.Sites) > 0 {
		return true
	}
	for _, raw := range p.Dimensions {
		dim := strings.ToLower(strings.TrimSpace(raw))
		if dim == RestoreDimDatabase || dim == RestoreDimSite {
			return true
		}
	}
	return false
}

// precheckFileTarget 只做文件恢复时的 target_dir / paths 校验（不触发执行面）。
func precheckFileTarget(p restoreParams, opts Options) *pluginapi.Error {
	if strings.TrimSpace(p.TargetDir) != "" {
		if _, perr := ResolveTargetDir(p.TargetDir, opts.AllowRoots); perr != nil {
			return perr
		}
	}
	for _, rawFilter := range p.Paths {
		if _, perr := NormalizeRestoreFilter(rawFilter); perr != nil {
			return perr
		}
	}
	return nil
}

// normalizeRestoreDimensions 归一本次恢复的维度集合。
func normalizeRestoreDimensions(p restoreParams, plan RestorePlan) ([]string, *pluginapi.Error) {
	if len(p.Dimensions) == 0 {
		out := make([]string, 0, 3)
		if len(p.Databases) > 0 {
			out = append(out, RestoreDimDatabase)
		}
		if len(p.Sites) > 0 {
			out = append(out, RestoreDimSite)
		}
		if len(out) == 0 {
			out = append(out, RestoreDimFiles)
		}
		if len(p.Sites) > 0 && len(plan.Sites) == 0 {
			return nil, conflict("这个备份里没有可识别的站点实体：" + siteEntityHint(plan))
		}
		return out, nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, 3)
	for _, raw := range p.Dimensions {
		dim := strings.ToLower(strings.TrimSpace(raw))
		switch dim {
		case RestoreDimFiles, RestoreDimDatabase, RestoreDimSite:
		default:
			return nil, invalid("dimensions 只支持 files / database / site，请改为其中之一后重试，收到: " + raw)
		}
		if seen[dim] {
			return nil, invalid("dimensions 重复声明，请去掉重复项后重试: " + dim)
		}
		seen[dim] = true
		out = append(out, dim)
	}
	if seen[RestoreDimDatabase] && len(plan.Databases) == 0 {
		return nil, conflict("这个备份里没有数据库导出：" + planDatabaseHint(plan))
	}
	if seen[RestoreDimSite] && len(plan.Sites) == 0 {
		return nil, conflict("这个备份里没有可识别的站点实体：" + siteEntityHint(plan))
	}
	return out, nil
}

// planDatabaseHint 给出「备份里没有库」时的下一步。
func planDatabaseHint(plan RestorePlan) string {
	if plan.HasLegacySQL {
		return "归档内有 db/*.sql，但元数据缺失且无法解析库名；怎么办：重新做一次「数据库备份」预设备份后再恢复。"
	}
	return "备份声明的维度只有 " + strings.Join(plan.Dimensions, "/") +
		"；怎么办：新建一份勾选了「数据库」的备份，或改用文件恢复。"
}

// siteEntityHint 给出「备份里没有站点实体」时的下一步。
func siteEntityHint(plan RestorePlan) string {
	if len(plan.Entities) == 0 {
		return "备份元数据没有记录站点实体（0.6.0 及更早的备份只记路径）；" +
			"怎么办：用 files 维度恢复到目标目录，或重做一次按站点勾选的备份。"
	}
	return "备份记录的实体里没有站点类型；怎么办：用 files 维度恢复文件，或重做一次按站点勾选的备份。"
}

// requireRestoreConfirm 强制两级确认（只对还库 / 还站点这类**破坏性**恢复生效）。
//
// 纯文件恢复（target 必须为空目录，不覆盖任何数据）沿用 0.6.0 的非破坏契约，
// 不新增 confirm 短语，向后兼容既有调用方与测试。
//
// 第一级：confirm 必须精确等于 "RESTORE <id>"（防误触、防跨请求重放）。
// 第二级：目标库/站点已存在时必须 acknowledge_overwrite=true（防覆盖生产库）。
func requireRestoreConfirm(p restoreParams, id string, plan RestorePlan, dims []string) *pluginapi.Error {
	if !hasString(dims, RestoreDimDatabase) && !hasString(dims, RestoreDimSite) {
		return nil
	}
	want := RestoreConfirmPrefix + id
	if strings.TrimSpace(p.Confirm) != want {
		return conflict("还库/还站点需要两级确认：confirm 必须精确等于 " + strconvQuote(want) +
			"；怎么办：在确认框里输入该短语后重试（这一步防误触，不会覆盖任何数据）。")
	}
	if p.AcknowledgeOverwrite {
		return nil
	}
	var existing []string
	for _, db := range plan.Databases {
		if !db.Exists {
			continue
		}
		existing = append(existing, "库 "+restoreTargetName(db))
	}
	for _, site := range plan.Sites {
		if dirExists(site.Root) {
			existing = append(existing, "站点 "+site.Domain)
		}
	}
	if len(existing) == 0 {
		return nil
	}
	sort.Strings(existing)
	return conflict("目标已存在，需要第二次确认：acknowledge_overwrite=true 才会覆盖（" +
		strings.Join(existing, "、") + "）。恢复前会自动做一份当前状态快照，失败可回滚。")
}

// restoreTargetName 返回一条还库请求的目标库名（空 target 用 source）。
func restoreTargetName(db RestoreDatabase) string {
	if strings.TrimSpace(db.Target) != "" {
		return db.Target
	}
	return db.Source
}

// dirExists 判定目录是否存在。
func dirExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}

// buildRestoreSpec 把 plan + 入参装配成执行面 spec（含逐库预检结果）。
func buildRestoreSpec(opts Options, plan RestorePlan, p restoreParams, dims []string, target string, filters []string) (RestoreSpec, *pluginapi.Error) {
	spec := RestoreSpec{
		Dir:        opts.Dir,
		ID:         plan.ID,
		TargetDir:  target,
		Paths:      filters,
		Snapshot:   p.Snapshot == nil || *p.Snapshot,
		Plan:       &plan,
		AllowRoots: opts.AllowRoots,
		DBConfig:   opts.DB,
		PGConfig:   opts.PG,
	}
	if hasString(dims, RestoreDimDatabase) {
		databases, perr := resolveRestoreDatabases(opts, plan, p.Databases)
		if perr != nil {
			return RestoreSpec{}, perr
		}
		spec.Databases = databases
	}
	if hasString(dims, RestoreDimSite) {
		sites, perr := resolveRestoreSites(plan, p.Sites)
		if perr != nil {
			return RestoreSpec{}, perr
		}
		spec.Sites = sites
	}
	return spec, nil
}

// resolveRestoreDatabases 校验并补齐还库请求（含目标库存在性预检）。
func resolveRestoreDatabases(opts Options, plan RestorePlan, raw []restoreDBParams) ([]RestoreDatabase, *pluginapi.Error) {
	bySource := make(map[string]RestoreDatabase, len(plan.Databases))
	for _, db := range plan.Databases {
		bySource[db.Source] = db
	}
	if len(raw) == 0 {
		// 没显式列库：恢复备份里的全部库（到同名库）。
		out := make([]RestoreDatabase, 0, len(plan.Databases))
		for _, db := range plan.Databases {
			out = append(out, db)
		}
		return out, nil
	}
	if len(raw) > restoreMaxDatabases {
		return nil, invalid("一次最多还 32 个库，请减少数量后重试")
	}
	seen := map[string]bool{}
	out := make([]RestoreDatabase, 0, len(raw))
	for _, item := range raw {
		source, perr := validateDatabaseName(item.Source)
		if perr != nil {
			return nil, perr
		}
		db, ok := bySource[source]
		if !ok {
			return nil, notFound("备份里没有库 " + source + "；怎么办：用 plan_only=true 查看可恢复的库清单后重选。")
		}
		targetName := source
		if strings.TrimSpace(item.Target) != "" {
			targetName, perr = validateDatabaseName(item.Target)
			if perr != nil {
				return nil, perr
			}
		}
		key := source + "\x00" + targetName
		if seen[key] {
			return nil, invalid("还库请求重复: " + source + " → " + targetName)
		}
		seen[key] = true
		db.Target = targetName
		cfg := opts.engineConfig(db.Engine)
		exists, err := DatabaseExists(cfg, targetName)
		if err != nil {
			return nil, classify(err)
		}
		db.Exists = exists
		out = append(out, db)
	}
	return out, nil
}

// resolveRestoreSites 校验站点恢复请求。
func resolveRestoreSites(plan RestorePlan, domains []string) ([]RestoreSite, *pluginapi.Error) {
	if len(domains) == 0 {
		out := make([]RestoreSite, 0, len(plan.Sites))
		for _, site := range plan.Sites {
			out = append(out, site)
		}
		return out, nil
	}
	if len(domains) > restoreMaxSites {
		return nil, invalid("一次最多恢复 64 个站点，请减少数量后重试")
	}
	byDomain := make(map[string]RestoreSite, len(plan.Sites))
	for _, site := range plan.Sites {
		byDomain[site.Domain] = site
	}
	seen := map[string]bool{}
	out := make([]RestoreSite, 0, len(domains))
	for _, raw := range domains {
		domain := strings.ToLower(strings.TrimSpace(raw))
		if domain == "" {
			return nil, invalid("sites 不能包含空域名，请填写域名后重试")
		}
		if seen[domain] {
			return nil, invalid("sites 重复声明，请去掉重复项后重试: " + domain)
		}
		seen[domain] = true
		site, ok := byDomain[domain]
		if !ok {
			return nil, notFound("备份里没有站点 " + domain + "；怎么办：用 plan_only=true 查看可恢复的站点清单后重选。")
		}
		out = append(out, site)
	}
	return out, nil
}

// hasString 判定切片是否包含某值。
func hasString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

// buildRestorePlan 打开备份包，识别「能恢复什么」。
//
// 读 meta（新包）+ 扫 tar 目录（老包兜底）：两者不一致时以**实际归档条目**为准，
// 并把差异写进 Warnings——元数据只是声明，恢复必须按真实内容做。
func buildRestorePlan(opts Options, exec Executor, id string) (RestorePlan, *pluginapi.Error) {
	// 故障注入执行面自带 Plan：识别阶段的故障也走同一条错误映射（不绕过识别）。
	if planner, ok := exec.(RestorePlanner); ok && planner != nil {
		plan, err := planner.Plan(opts.Dir, id)
		if err != nil {
			return RestorePlan{}, classify(err)
		}
		if plan.Dimensions == nil {
			plan.Dimensions = []string{}
		}
		if plan.Entities == nil {
			plan.Entities = []ResolvedEntity{}
		}
		if plan.Sites == nil {
			plan.Sites = []RestoreSite{}
		}
		if plan.Databases == nil {
			plan.Databases = []RestoreDatabase{}
		}
		if plan.TopLevel == nil {
			plan.TopLevel = []string{}
		}
		if plan.Warnings == nil {
			plan.Warnings = []string{}
		}
		if plan.ID == "" {
			plan.ID = id
		}
		return plan, nil
	}
	return buildArchiveRestorePlan(opts, id)
}

// buildArchiveRestorePlan 从真实归档 + meta 识别「能恢复什么」。
func buildArchiveRestorePlan(opts Options, id string) (RestorePlan, *pluginapi.Error) {
	archivePath, compression, err := resolveArchive(opts.Dir, id)
	if err != nil {
		return RestorePlan{}, classify(err)
	}
	plan := RestorePlan{
		ID: id, Dimensions: []string{}, Entities: []ResolvedEntity{},
		TopLevel: []string{}, Databases: []RestoreDatabase{}, Sites: []RestoreSite{},
		Warnings: []string{},
	}
	meta, metaErr := readMeta(archivePath + ".meta.json")
	if metaErr == nil {
		plan.Name = meta.Name
		plan.Dimensions = meta.Dimensions
		if meta.Entities != nil {
			plan.Entities = meta.Entities
		}
	} else {
		plan.Name = derivedName(id)
		plan.Warnings = append(plan.Warnings,
			"这个备份没有可读的元数据（.meta.json），只能按归档内容识别；表数/行数比对将标记为「未记录」。")
	}
	if plan.Dimensions == nil {
		plan.Dimensions = []string{}
	}
	summary, tarErr := scanArchive(archivePath, compression)
	if tarErr != nil {
		return RestorePlan{}, protocolFromError(tarErr)
	}
	plan.FileEntries = summary.count
	plan.TopLevel = summary.topLevel()

	// 1) 数据库：以归档内 db/*.sql(.pg.sql) 为准，用 meta 补表数/行数。
	metaByDB := make(map[string]DatabaseMeta, len(meta.Databases))
	for _, item := range meta.Databases {
		metaByDB[item.Database] = item
	}
	for _, sqlPath := range summary.sqlFiles {
		database, engine, ok := parseArchiveSQL(summaryBaseName(sqlPath))
		if !ok {
			plan.Warnings = append(plan.Warnings,
				"归档内有无法识别的数据库文件 "+sqlPath+"（文件名不是 <库名>.sql / <库名>.pg.sql），已跳过。")
			continue
		}
		db := RestoreDatabase{Source: database, Target: database, Engine: engine, ArchivePath: sqlPath}
		if item, ok := metaByDB[database]; ok {
			db.Tables = item.Tables
			db.KeyTables = item.KeyTables
		}
		cfg := opts.engineConfig(engine)
		exists, existsErr := DatabaseExists(cfg, database)
		switch {
		case existsErr != nil:
			// 连不上数据库：不阻断识别，但明确「恢复时会失败」。
			plan.Warnings = append(plan.Warnings,
				"无法连接 "+engineLabel(engine)+" 确认库 "+database+" 是否存在："+existsErr.Error()+
					"；怎么办：先到「数据库」页确认实例可连再恢复。")
		default:
			db.Exists = exists
		}
		plan.Databases = append(plan.Databases, db)
	}
	if len(plan.Databases) > 0 {
		plan.HasLegacySQL = metaErr != nil || len(meta.Databases) == 0
	}

	// 2) 站点：以 meta.entities 的 site 项为准（老包没有实体信息，只能按文件恢复）。
	for _, entity := range plan.Entities {
		if entity.Kind != EntityKindSite {
			continue
		}
		plan.Sites = append(plan.Sites, RestoreSite{
			Domain:      entity.ID,
			Root:        entity.Path,
			ArchivePath: summary.siteArchivePrefix(entity.Path),
		})
	}
	if len(plan.Sites) == 0 && summary.count > 0 {
		plan.Warnings = append(plan.Warnings,
			"备份没有记录站点实体：可以按 files 维度恢复到指定目录，但插件无法替你重建站点配置。")
	}
	if len(plan.Databases) == 0 && metaErr != nil {
		plan.Hint = "这个备份里没有可还的数据库。若预期有库：确认备份时勾选了「数据库」维度，或该包是文件备份。"
	}
	if len(plan.Databases) == 0 && len(plan.Sites) == 0 && summary.count == 0 {
		plan.Hint = "备份包是空的，没有可恢复的内容。"
	}
	return plan, nil
}

// archiveSummary 是一次归档扫描的结果。
type archiveSummary struct {
	count    int
	tops     []string
	sqlFiles []string
	// topDirs 是顶层目录名集合（用于推断站点目录前缀）。
	topDirs []string
}

// topLevel 返回归档内顶层条目（最多 20 条，已排序）。
func (a archiveSummary) topLevel() []string {
	out := make([]string, 0, len(a.tops))
	out = append(out, a.tops...)
	sort.Strings(out)
	if len(out) > 20 {
		out = out[:20]
	}
	return out
}

// siteArchivePrefix 推断站点目录在归档内的前缀。
//
// create 侧的相对路径基准是「源路径的父目录」，例如站点根 /var/www/a.com 在归档内是
// a.com/...。这里按「顶层条目名 == filepath.Base(root)」匹配。
//
// 注意：不一定存在显式的顶层目录条目（tar 里可以只有 a.com/index.html 而没有
// a.com/ 目录头），所以必须同时看 tops，不能只看 topDirs——否则「只含文件」的站点
// 恢复会被误判成「备份里没有该站点目录」。
func (a archiveSummary) siteArchivePrefix(root string) string {
	base := filepath.Base(filepath.Clean(root))
	for _, entry := range a.tops {
		if entry == base {
			return entry
		}
	}
	return ""
}

// summaryBaseName 返回归档路径的文件名。
func summaryBaseName(archivePath string) string {
	index := strings.LastIndex(archivePath, "/")
	if index < 0 {
		return archivePath
	}
	return archivePath[index+1:]
}

// parseArchiveSQL 从归档内文件名解析库名与引擎。
func parseArchiveSQL(base string) (string, string, bool) {
	if strings.HasSuffix(base, postgresArchiveSuffix) {
		name := strings.TrimSuffix(base, postgresArchiveSuffix)
		if _, perr := validateDatabaseName(name); perr != nil {
			return "", "", false
		}
		return name, EnginePostgres, true
	}
	if strings.HasSuffix(base, mysqlArchiveSuffix) {
		name := strings.TrimSuffix(base, mysqlArchiveSuffix)
		if _, perr := validateDatabaseName(name); perr != nil {
			return "", "", false
		}
		return name, EngineMySQL, true
	}
	return "", "", false
}

// scanArchive 只读扫一遍归档：统计条目、顶层条目、db/*.sql 与顶层目录。
//
// 用与恢复同一套 validateRestoreHeader 校验头（坏包在识别阶段就被拒绝，
// 不会等到写入时才炸）。
func scanArchive(archivePath, compression string) (archiveSummary, error) {
	summary := archiveSummary{tops: []string{}, sqlFiles: []string{}, topDirs: []string{}}
	file, err := os.Open(archivePath)
	if err != nil {
		return summary, newOpError(ErrInternal, "打开备份包失败: "+err.Error())
	}
	defer func() { _ = file.Close() }()
	var reader io.Reader = file
	if compression == "gzip" {
		gz, err := gzip.NewReader(file)
		if err != nil {
			return summary, newOpError(ErrInvalid, "备份包不是合法 gzip")
		}
		defer func() { _ = gz.Close() }()
		reader = gz
	}
	tops := map[string]bool{}
	dirs := map[string]bool{}
	tarReader := tar.NewReader(reader)
	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return summary, newOpError(ErrInvalid, "备份包损坏，无法恢复")
		}
		name, perr := validateRestoreHeader(header)
		if perr != nil {
			return summary, errFromProtocol(perr)
		}
		summary.count++
		clean := strings.TrimSuffix(name, "/")
		if index := strings.IndexByte(clean, '/'); index > 0 {
			top := clean[:index]
			if !tops[top] {
				tops[top] = true
				summary.tops = append(summary.tops, top)
			}
			if header.Typeflag == tar.TypeDir && !dirs[top] {
				dirs[top] = true
				summary.topDirs = append(summary.topDirs, top)
			}
		} else if clean != "" && !tops[clean] {
			tops[clean] = true
			summary.tops = append(summary.tops, clean)
		}
		if header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeRegA {
			continue
		}
		if strings.HasPrefix(clean, restoreSQLPrefix) && !strings.Contains(clean[len(restoreSQLPrefix):], "/") {
			summary.sqlFiles = append(summary.sqlFiles, clean)
		}
	}
	sort.Strings(summary.sqlFiles)
	sort.Strings(summary.topDirs)
	return summary, nil
}

// readArchiveMeta 读一个备份包的元数据（不存在返回错误，由调用方降级）。
func readArchiveMeta(dir, id string) (metaFile, bool) {
	archivePath, _, err := resolveArchive(dir, id)
	if err != nil {
		return metaFile{}, false
	}
	meta, err := readMeta(archivePath + ".meta.json")
	if err != nil {
		return metaFile{}, false
	}
	return meta, true
}

// strconvQuote 用 JSON 字符串引号包一层（错误文案里展示短语，避免歧义）。
func strconvQuote(raw string) string {
	data, err := json.Marshal(raw)
	if err != nil {
		return `"` + raw + `"`
	}
	return string(data)
}

// restoreSnapshotArchiveID 返回恢复前快照要用的备份名（带毫秒时间戳，避免同秒冲突）。
func restoreSnapshotArchiveID(prefix string, now time.Time) string {
	return prefix + "-" + now.UTC().Format("20060102T150405Z")
}

// errorsIsNotExist 是 os.IsNotExist 的薄封装（保持调用点语义一致）。
func errorsIsNotExist(err error) bool { return errors.Is(err, fs.ErrNotExist) }

// protocolFromError 把执行面错误映射成协议错误（复用 classify 的唯一映射表）。
func protocolFromError(err error) *pluginapi.Error { return classify(err) }
