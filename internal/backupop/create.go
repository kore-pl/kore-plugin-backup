package backupop

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 备份维度：site（站点 / 任意白名单目录，按 paths 显式声明）与 db（MySQL 库）。
// 组合写在 dimensions 里，缺省 ["site"]（向后兼容只传 paths 的老调用方）。
const (
	DimensionSite = "site"
	DimensionDB   = "db"
)

// createParams 是 backup.create 的显式入参形状。
//
// preset 是预设 id：给出时只补齐未填字段（自定义字段优先）；完全零参数时
// 自动套默认预设，小白不填任何字段也能成功。
type createParams struct {
	Preset      string          `json:"preset,omitempty"`
	Name        string          `json:"name"`
	Dimensions  []string        `json:"dimensions,omitempty"`
	Paths       []string        `json:"paths,omitempty"`
	Exclude     []string        `json:"exclude,omitempty"`
	Compression string          `json:"compression,omitempty"`
	DB          *createDBParams `json:"db,omitempty"`
	// Targets 是按「站点 / 数据库实体」勾选的备份对象（实体维度，P0-2）。
	Targets []EntityRef `json:"targets,omitempty"`
}

// createDBParams 是 db 维度的显式入参：只声明库名，连接信息来自插件配置。
type createDBParams struct {
	Database string `json:"database"`
	// Engine 是引擎：mysql（缺省）/ postgres。
	Engine string `json:"engine,omitempty"`
}

// NormalizeDimensions 校验并归一 dimensions：缺省 site、只接受 site/db、去重并按固定顺序返回。
func NormalizeDimensions(raw []string) ([]string, *pluginapi.Error) {
	if len(raw) == 0 {
		return []string{DimensionSite}, nil
	}
	seen := map[string]bool{}
	for _, item := range raw {
		dimension := item
		switch dimension {
		case DimensionSite, DimensionDB:
		default:
			return nil, invalid("dimensions 只支持 site 与 db，请改为 site 或 db 后重试，收到: " + dimension)
		}
		if seen[dimension] {
			return nil, invalid("dimensions 重复声明，请去掉重复项后重试: " + dimension)
		}
		seen[dimension] = true
	}
	result := make([]string, 0, 2)
	if seen[DimensionSite] {
		result = append(result, DimensionSite)
	}
	if seen[DimensionDB] {
		result = append(result, DimensionDB)
	}
	return result, nil
}

// hasDimension 判定归一后的维度集合是否包含某项。
func hasDimension(dimensions []string, target string) bool {
	for _, dimension := range dimensions {
		if dimension == target {
			return true
		}
	}
	return false
}

// callCreate 处理 backup.create：校验 name / 维度 / paths 白名单 / exclude / compression，
// 再交给执行面真实打包；db 维度先 mysqldump 再归档。
//
// 每次调用都会落一条作业记录（pending → running → succeeded/failed），
// 进度由执行面按真实条目/字节回调刷新，不使用伪百分比。
func callCreate(raw json.RawMessage, opts Options, exec Executor) (json.RawMessage, *pluginapi.Error) {
	var p createParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	// 预设解析：显式 preset 或完全零参数时套默认预设；只补空字段。
	presetID := strings.TrimSpace(p.Preset)
	if presetID == "" && isZeroCreateParams(p) && defaultPresetID != "" {
		presetID = defaultPresetID
	}
	if presetID != "" {
		expansion, perr := expandBackupPreset(presetID, opts.AllowRoots)
		if perr != nil {
			return nil, perr
		}
		if expansion.RequiresDatabase && (p.DB == nil || strings.TrimSpace(p.DB.Database) == "") {
			return nil, invalid("请为预设补上数据库后重试：预设「" + presetLabel(presetID) + "」需要指定 db.database")
		}
		applyPreset(&p, expansion)
	}
	name, perr := ValidateName(p.Name)
	if perr != nil {
		return nil, perr
	}
	dimensions, perr := NormalizeDimensions(p.Dimensions)
	if perr != nil {
		return nil, perr
	}
	entityPlan, perr := resolveEntityTargets(p.Targets, opts)
	if perr != nil {
		return nil, perr
	}
	if len(entityPlan.Paths) > 0 {
		// 实体勾选隐含 site 维度：勾了站点就必须真的备站点。
		if !hasDimension(dimensions, DimensionSite) {
			dimensions = append([]string{DimensionSite}, dimensions...)
			dimensions, _ = NormalizeDimensions(dimensions)
		}
	}
	if len(entityPlan.Databases) > 0 && !hasDimension(dimensions, DimensionDB) {
		return nil, invalid("targets 里勾选了数据库实体，但 dimensions 没有 db；请加上 db 维度并填写 db.engine 后重试")
	}
	paths := make([]string, 0, len(p.Paths)+len(entityPlan.Paths))
	if hasDimension(dimensions, DimensionSite) {
		merged := append(append([]string{}, p.Paths...), entityPlan.Paths...)
		if len(merged) == 0 {
			return nil, invalid("site 维度的 paths 不能为空，请填写 paths 或在 targets 里勾选站点实体后重试")
		}
		for _, rawPath := range merged {
			abs, perr := ResolveBackupPath(rawPath, opts.AllowRoots)
			if perr != nil {
				return nil, perr
			}
			paths = append(paths, abs)
		}
	} else if len(p.Paths) > 0 {
		return nil, invalid("dimensions 不含 site 时不能传 paths，请删掉 paths 或加上 site 维度后重试")
	}
	if perr := ValidateExclude(p.Exclude); perr != nil {
		return nil, perr
	}
	compression, perr := NormalizeCompression(p.Compression)
	if perr != nil {
		return nil, perr
	}
	var dbs []DBSpec
	// 实体勾选的数据库与 db.database 是同一维度的两种表达：都在这里合成 DBSpec 列表。
	// 实体优先决定引擎（PG 实体必须用 PG 客户端导出），显式 db.engine 只作用于 db.database。
	for _, entity := range entityPlan.Databases {
		engine := EngineMySQL
		for _, resolved := range entityPlan.Resolved {
			if resolved.Kind == EntityKindDatabase && resolved.ID == entity {
				if resolved.Engine != "" {
					engine = resolved.Engine
				}
				break
			}
		}
		dbs = append(dbs, DBSpec{Database: entity, Engine: engine})
	}
	if hasDimension(dimensions, DimensionDB) {
		if p.DB == nil && len(dbs) == 0 {
			return nil, invalid("db 维度需要 db.database，或在 targets 里勾选一个数据库实体")
		}
		if p.DB != nil {
			database, perr := validateDatabaseName(p.DB.Database)
			if perr != nil {
				return nil, perr
			}
			engine, perr := NormalizeEngine(p.DB.Engine)
			if perr != nil {
				return nil, perr
			}
			if perr := ValidateEngineConfig(opts.engineConfig(engine)); perr != nil {
				return nil, perr
			}
			// 实体已经覆盖同一个库时不再重复导出（同一份数据打包两次只是浪费）。
			covered := false
			for _, existing := range dbs {
				if existing.Database == database {
					covered = true
				}
			}
			if !covered {
				dbs = append(dbs, DBSpec{Database: database, Engine: engine})
			}
		}
	} else if p.DB != nil {
		return nil, invalid("dimensions 不含 db 时不能传 db，请删掉 db 或加上 db 维度后重试")
	}

	tracker := newJobTracker(stateStoreFor(exec), opts.Dir, name, dimensions)
	tracker.markRunning()

	started := time.Now()
	data, err := exec.Create(CreateSpec{
		Dir:         opts.Dir,
		Name:        name,
		Paths:       paths,
		Exclude:     p.Exclude,
		Compression: compression,
		MaxBytes:    opts.MaxBytes,
		MaxEntries:  opts.MaxEntries,
		Dimensions:  dimensions,
		DBs:         dbs,
		DBConfig:    opts.DB,
		PGConfig:    opts.PG,
		Entities:    entityPlan.Resolved,
		Progress:    tracker.progress,
	})
	if err != nil {
		tracker.finish(CreateData{}, err)
		return nil, classify(err)
	}
	data.DurationMS = elapsedMS(started)
	ensureStringSlices(&data.Skipped, &data.Warnings)
	if data.CreatedAt == "" {
		data.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if len(data.Dimensions) == 0 {
		data.Dimensions = dimensions
	}
	if data.Stages == nil {
		data.Stages = []JobStage{}
	}
	tracker.finish(data, nil)
	record := tracker.snapshot()
	data.Job = &record
	data.Preset = presetID
	return encode(data)
}

// ensureStringSlices 把 nil 切片替换为空切片，保证 JSON 输出是 [] 而不是 null。
func ensureStringSlices(items ...*[]string) {
	for _, item := range items {
		if *item == nil {
			*item = []string{}
		}
	}
}
