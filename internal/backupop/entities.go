package backupop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// 实体维度：备份对象从「路径 + 库名」升级为「站点 / 数据库」这类用户心智里的对象。
//
// 两个实体来源各自只读、各自有明确来源标注：
//   - 站点：读 site 插件的站点清单（<state>/plugins/site/kore-site-manifest.json，
//     由 site 插件的 vhostStore 维护），再解析每个 vhost 的 root。**不 dial site 的
//     socket**（PLUGIN-PROTOCOL §2 禁止插件间直连），也不改 site 的任何文件；
//   - 数据库：读 db 插件落盘的实例配置（<state>/plugins/db-mysql/config.json 与
//     db-postgres 同名文件）拿到连接信息，再跑一条只读 SELECT 列库。
//
// 两个来源都「读不到就声明读不到」：清单缺失/损坏时如实标 reason，不猜、不编造实体。
const (
	// siteManifestName 与 site 插件 sites.go 的 manifestName 同源（kore-site-manifest.json）。
	siteManifestName = "kore-site-manifest.json"
	// sitePluginStateDir 是 site 插件状态目录的末两段（<state>/plugins/site）。
	sitePluginStateDir = "plugins/site"
	// EntityKindSite 是站点实体。
	EntityKindSite = "site"
	// EntityKindDatabase 是数据库实体。
	EntityKindDatabase = "database"
	// entityReadTimeout 是实体探测里单次 DB 查询的超时（与只读列表同口径）。
	maxEntities = 200
)

// BackupEntity 是一个可备份的实体。
//
// 字段全部显式（G-24）：前端按 kind 分组渲染，按 id 勾选，按 detail 解释影响面。
type BackupEntity struct {
	// Kind 是实体类型：site / database。
	Kind string `json:"kind"`
	// ID 是实体标识：站点为域名，数据库为库名。
	ID string `json:"id"`
	// Label 是给用户看的名字（站点：域名；库：库名）。
	Label string `json:"label"`
	// Detail 是影响面的一句话（站点根目录 / 引擎与大小）。
	Detail string `json:"detail,omitempty"`
	// Available 表示当前可直接备份（站点目录存在且在允许根路径内 / 库连接可读）。
	Available bool `json:"available"`
	// Reason 是 Available=false 的原因与下一步（可读、可执行）。
	Reason string `json:"reason,omitempty"`
	// SiteRoot 是站点根目录（仅 kind=site 且解析到时非空）。
	SiteRoot string `json:"site_root,omitempty"`
	// Engine 是数据库引擎（仅 kind=database：mysql / postgres）。
	Engine string `json:"engine,omitempty"`
}

// EntityList 是 backup.targets 的结果。
type EntityList struct {
	Entities []BackupEntity `json:"entities"`
	// Sites / Databases 是分类计数，前端用来渲染「N 个站点 · M 个数据库」。
	Sites     int `json:"sites"`
	Databases int `json:"databases"`
	// SiteSource / DatabaseSource 如实说明每个来源读的是哪个文件；
	// 读不到时 Status=failed 且 Reason 给下一步。
	SiteSource     EntitySource `json:"site_source"`
	DatabaseSource EntitySource `json:"database_source"`
	// DetectedAt 是探测时间（RFC3339，UTC）。
	DetectedAt string `json:"detected_at"`
	// Hint 是「一个实体都没有」时的下一步。
	Hint string `json:"hint,omitempty"`
}

// EntitySource 是一个实体来源的读取状态（不泄露宿主绝对路径细节以外的东西）。
type EntitySource struct {
	// Plugin 是提供该实体的插件 id。
	Plugin string `json:"plugin"`
	// Status ∈ ok / missing / failed。
	Status string `json:"status"`
	// Count 是读到的实体数。
	Count int `json:"count"`
	// Reason 是 missing / failed 时的原因与下一步。
	Reason string `json:"reason,omitempty"`
}

// 实体来源状态枚举。
const (
	EntitySourceOK      = "ok"
	EntitySourceMissing = "missing"
	EntitySourceFailed  = "failed"
)

// siteManifestFile 是 site 插件清单的显式形状（只取本插件需要的字段）。
//
// site 侧结构：{"version":1,"sites":{"<domain>":"<vhost path>"}}。
type siteManifestFile struct {
	Version int               `json:"version"`
	Sites   map[string]string `json:"sites"`
}

// dbInstanceConfig 是 db 插件配置里本插件需要的字段（只读，两边字段名不同）。
type dbMysqlConfigFile struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	User     string `json:"user"`
	Password string `json:"password"`
}

// dbPostgresConfigFile 是 db-postgres 的配置形状。
type dbPostgresConfigFile struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	User     string `json:"user"`
	Password string `json:"password"`
}

// entitiesParams 是 backup.targets 的显式入参形状。
type entitiesParams struct {
	// Refresh 保留字段（探测本身无缓存，恒为一次真实读取）。
	Refresh bool `json:"refresh,omitempty"`
}

// callTargets 处理 backup.targets：聚合站点与数据库实体。
func callTargets(raw json.RawMessage, opts Options, exec Executor) (json.RawMessage, *pluginapi.Error) {
	var p entitiesParams
	if perr := decodeParams(raw, &p); perr != nil {
		return nil, perr
	}
	result := DetectEntities(opts, time.Now())
	return encode(result)
}

// DetectEntities 聚合两类实体；任何一类读不到都如实标注，不阻塞另一类。
func DetectEntities(opts Options, now time.Time) EntityList {
	result := EntityList{
		Entities:   []BackupEntity{},
		SiteSource: EntitySource{Plugin: "site", Status: EntitySourceMissing, Reason: "未提供状态目录，无法定位 site 插件清单"},
		DatabaseSource: EntitySource{
			Plugin: "db-mysql", Status: EntitySourceMissing, Reason: "未提供状态目录，无法定位数据库插件配置",
		},
		DetectedAt: now.UTC().Format(time.RFC3339),
	}
	if strings.TrimSpace(opts.StateDir) != "" {
		sites, source := detectSiteEntities(opts)
		result.Entities = append(result.Entities, sites...)
		result.SiteSource = source
	}
	databases, source := detectDatabaseEntities(opts)
	result.Entities = append(result.Entities, databases...)
	result.DatabaseSource = source
	result.Sites = countKind(result.Entities, EntityKindSite)
	result.Databases = countKind(result.Entities, EntityKindDatabase)
	if len(result.Entities) == 0 {
		result.Hint = "没有可备份的实体。怎么办：①先到「网站」页建站点，或在「数据库」页连上 MySQL / PostgreSQL；" +
			"②已经建好但这里仍为空，点「重新检测」；③也可以直接在下面手填路径与库名做自定义备份。"
	}
	return result
}

// countKind 统计某类实体数。
func countKind(entities []BackupEntity, kind string) int {
	total := 0
	for _, entity := range entities {
		if entity.Kind == kind {
			total++
		}
	}
	return total
}

// pluginStateDir 返回另一个插件的状态目录：<KORE_STATE_DIR>/plugins/<id>。
//
// 只读：本插件不改那里的任何文件。
func pluginStateDir(stateDir, pluginID string) string {
	return filepath.Join(filepath.Clean(stateDir), "plugins", pluginID)
}

// detectSiteEntities 读 site 插件清单，按域名给出站点实体与根目录。
//
// 根目录从 vhost 的 root 指令解析（与 site 插件 get.go 同口径：只认行首 root）。
// 解析不到根目录时 Available=false + reason（备份一个不知道路径的站点没有意义）。
func detectSiteEntities(opts Options) ([]BackupEntity, EntitySource) {
	source := EntitySource{Plugin: "site", Status: EntitySourceMissing}
	manifestPath := filepath.Join(pluginStateDir(opts.StateDir, "site"), siteManifestName)
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		if os.IsNotExist(err) {
			source.Reason = "site 插件还没有站点清单（未建过站点）。怎么办：先到「网站」页建一个站点，再点「重新检测」。"
		} else {
			source.Status = EntitySourceFailed
			source.Reason = "读取 site 插件站点清单失败（权限或磁盘问题）：" + err.Error() + "；可改用手填路径备份。"
		}
		return []BackupEntity{}, source
	}
	var manifest siteManifestFile
	if err := json.Unmarshal(data, &manifest); err != nil {
		source.Status = EntitySourceFailed
		source.Reason = "site 插件站点清单不是合法 JSON，已跳过；可改用手填路径备份。"
		return []BackupEntity{}, source
	}
	domains := make([]string, 0, len(manifest.Sites))
	for domain := range manifest.Sites {
		domains = append(domains, domain)
	}
	sort.Strings(domains)
	entities := make([]BackupEntity, 0, len(domains))
	for _, domain := range domains {
		if len(entities) >= maxEntities {
			break
		}
		entity := BackupEntity{Kind: EntityKindSite, ID: domain, Label: domain}
		vhostPath := manifest.Sites[domain]
		root := siteRootFromVHost(vhostPath)
		switch {
		case root == "":
			entity.Reason = "该站点的 vhost 里没有可解析的 root 指令；怎么办：到「网站」页打开站点确认根目录，或手填路径备份。"
		case !underAnyRoot(root, opts.AllowRoots):
			entity.SiteRoot = root
			entity.Reason = "站点目录不在允许的根路径内；怎么办：到「备份设置 → 允许的根路径」加入它，再点「重新检测」。"
		default:
			entity.SiteRoot = root
			entity.Available = true
			entity.Detail = "站点目录 " + root
		}
		if entity.Detail == "" && entity.SiteRoot != "" {
			entity.Detail = "站点目录 " + entity.SiteRoot
		}
		entities = append(entities, entity)
	}
	source.Status = EntitySourceOK
	source.Count = len(entities)
	if len(entities) == 0 {
		source.Status = EntitySourceOK
		source.Reason = "site 插件清单存在但没有站点。怎么办：先到「网站」页建一个站点。"
	}
	return entities, source
}

// siteRootFromVHost 从 vhost 文件里解析行首 root 指令；读不到返回空串。
func siteRootFromVHost(vhostPath string) string {
	if strings.TrimSpace(vhostPath) == "" {
		return ""
	}
	data, err := os.ReadFile(vhostPath)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "root ") {
			continue
		}
		value := strings.TrimSpace(strings.TrimPrefix(trimmed, "root "))
		return strings.TrimSuffix(value, ";")
	}
	return ""
}

// detectDatabaseEntities 读 db 插件配置并列出库。
//
// 顺序：MySQL 配置优先（本插件的 db 维度只支持两个引擎，各读一个默认实例）。
// 配置读不到就如实标 missing/failed；连不上就标 failed 并把客户端错误原样转述。
func detectDatabaseEntities(opts Options) ([]BackupEntity, EntitySource) {
	source := EntitySource{Plugin: "db-mysql", Status: EntitySourceMissing}
	entities := make([]BackupEntity, 0, 8)
	mysqlEntities, mysqlSource := detectOneEngine(opts, EngineMySQL)
	entities = append(entities, mysqlEntities...)
	source = mysqlSource
	pgEntities, pgSource := detectOneEngine(opts, EnginePostgres)
	if pgSource.Status == EntitySourceOK && len(pgEntities) > 0 {
		source.Plugin = "db-mysql+db-postgres"
	}
	entities = append(entities, pgEntities...)
	source.Count = len(entities)
	if source.Status != EntitySourceOK && pgSource.Status == EntitySourceOK {
		source = pgSource
		source.Count = len(entities)
	}
	if source.Status == EntitySourceOK && len(entities) == 0 {
		source.Reason = "数据库插件已配置但没列出任何业务库（系统库已排除）。怎么办：到「数据库」页确认实例可连、或建一个业务库。"
	}
	if source.Status == EntitySourceMissing && pgSource.Status == EntitySourceFailed {
		source = pgSource
	}
	return entities, source
}

// detectOneEngine 探测一个引擎的库列表。
//
// 连接信息（host/port/user/password）读 db 插件配置；客户端路径用本插件自己的配置
// （opts.DB / opts.PG 的 DumpBin/ClientBin），因为「用什么客户端」是 backup 插件的
// 职责，不是 db 插件的。
func detectOneEngine(opts Options, engine string) ([]BackupEntity, EntitySource) {
	pluginID := "db-mysql"
	if engine == EnginePostgres {
		pluginID = "db-postgres"
	}
	source := EntitySource{Plugin: pluginID, Status: EntitySourceMissing}
	conn, perr := loadEngineConnection(opts.StateDir, engine)
	if perr != nil {
		source.Status = EntitySourceFailed
		source.Reason = perr.Message
		return []BackupEntity{}, source
	}
	if conn == nil {
		source.Reason = pluginID + " 插件还没有连接配置。怎么办：先到「数据库」页连上一个 " +
			engineLabel(engine) + " 实例，再点「重新检测」。"
		return []BackupEntity{}, source
	}
	cfg := opts.engineConfig(engine)
	cfg.Host, cfg.Port, cfg.User, cfg.Password = conn.Host, conn.Port, conn.User, conn.Password
	names, err := ListDatabases(cfg)
	if err != nil {
		source.Status = EntitySourceFailed
		source.Reason = "读取 " + engineLabel(engine) + " 库列表失败：" + err.Error() +
			"；怎么办：到「数据库」页确认实例可连、账号有权限后重试，或手填库名备份。"
		return []BackupEntity{}, source
	}
	entities := make([]BackupEntity, 0, len(names))
	for _, name := range names {
		if len(entities) >= maxEntities {
			break
		}
		entities = append(entities, BackupEntity{
			Kind:      EntityKindDatabase,
			ID:        name,
			Label:     name,
			Detail:    engineLabel(engine) + " 库 · " + strings.TrimSpace(cfg.Host),
			Available: true,
			Engine:    engine,
		})
	}
	source.Status = EntitySourceOK
	source.Count = len(entities)
	return entities, source
}

// engineLabel 返回用户可读的引擎名。
func engineLabel(engine string) string {
	if engine == EnginePostgres {
		return "PostgreSQL"
	}
	return "MySQL"
}

// loadEngineConnection 读另一个 db 插件的配置文件，返回连接信息（缺配置返回 nil, nil）。
//
// 只读；密码只留在内存里用于本次列库，不进任何结果字段。
func loadEngineConnection(stateDir, engine string) (*EngineConfig, *pluginapi.Error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, nil
	}
	pluginID := "db-mysql"
	if engine == EnginePostgres {
		pluginID = "db-postgres"
	}
	path := filepath.Join(pluginStateDir(stateDir, pluginID), "config.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, invalid("请检查插件配置后重试，读取 " + pluginID + " 配置失败（权限或磁盘问题）：" + err.Error())
	}
	cfg := EngineConfig{Engine: engine}
	if engine == EnginePostgres {
		var values dbPostgresConfigFile
		if err := json.Unmarshal(data, &values); err != nil {
			return nil, invalid(pluginID + " 配置不是合法 JSON，无法探测库列表；可手填库名备份。")
		}
		cfg.Host, cfg.Port, cfg.User, cfg.Password = values.Host, values.Port, values.User, values.Password
	} else {
		var values dbMysqlConfigFile
		if err := json.Unmarshal(data, &values); err != nil {
			return nil, invalid(pluginID + " 配置不是合法 JSON，无法探测库列表；可手填库名备份。")
		}
		cfg.Host, cfg.Port, cfg.User, cfg.Password = values.Host, values.Port, values.User, values.Password
	}
	if strings.TrimSpace(cfg.Host) == "" {
		return nil, nil
	}
	if cfg.Port == 0 {
		cfg.Port = 3306
		if engine == EnginePostgres {
			cfg.Port = 5432
		}
	}
	// 连接信息只校验 host/port/user 非空；客户端路径由调用方（opts）提供。
	if strings.TrimSpace(cfg.Host) == "" || cfg.Port < 1 || cfg.Port > 65535 ||
		strings.TrimSpace(cfg.User) == "" {
		return nil, invalid(pluginID + " 配置不完整：主机/端口/用户不能为空；到「数据库」页补全后重试。")
	}
	return &cfg, nil
}

// entityBackupPlan 把勾选的实体展开成备份参数：站点 → 路径，数据库 → 库名。
//
// 显式声明 target 是唯一事实来源：实体不存在、不可用、重复一律拒绝，不静默降级。
type entityBackupPlan struct {
	Paths     []string
	Databases []string
	Resolved  []ResolvedEntity
}

// ResolvedEntity 是「勾选的实体 → 实际备份范围」的回执，写进备份元数据。
type ResolvedEntity struct {
	Kind   string `json:"kind"`
	ID     string `json:"id"`
	Label  string `json:"label"`
	Path   string `json:"path,omitempty"`
	Engine string `json:"engine,omitempty"`
}

// resolveEntityTargets 把实体勾选解析成路径与库名；任何一项非法都整体拒绝。
func resolveEntityTargets(raw []EntityRef, opts Options) (entityBackupPlan, *pluginapi.Error) {
	plan := entityBackupPlan{Paths: []string{}, Databases: []string{}, Resolved: []ResolvedEntity{}}
	if len(raw) == 0 {
		return plan, nil
	}
	if len(raw) > maxEntities {
		return plan, invalid("一次最多勾选 200 个实体，请减少勾选数量后重试")
	}
	available := DetectEntities(opts, time.Now())
	index := make(map[string]BackupEntity, len(available.Entities))
	for _, entity := range available.Entities {
		index[entity.Kind+"\x00"+entity.ID] = entity
	}
	seen := map[string]bool{}
	for _, ref := range raw {
		kind := strings.ToLower(strings.TrimSpace(ref.Kind))
		id := strings.TrimSpace(ref.ID)
		if kind != EntityKindSite && kind != EntityKindDatabase {
			return plan, invalid("targets.kind 只支持 site 与 database，请改为其中之一后重试，收到: " + ref.Kind)
		}
		if id == "" {
			return plan, invalid("targets.id 不能为空，请填写实体 id 后重试")
		}
		key := kind + "\x00" + id
		if seen[key] {
			return plan, invalid("targets 重复声明，请去掉重复项后重试: " + kind + "/" + id)
		}
		seen[key] = true
		entity, ok := index[key]
		if !ok {
			return plan, notFound("实体不存在：" + kind + "/" + id +
				"；怎么办：点「重新检测」刷新实体清单后重选，或改用自定义路径/库名备份。")
		}
		if !entity.Available {
			reason := entity.Reason
			if reason == "" {
				reason = "该实体当前不可备份"
			}
			return plan, conflict("实体「" + entity.Label + "」不可备份：" + reason)
		}
		if kind == EntityKindSite {
			plan.Paths = append(plan.Paths, entity.SiteRoot)
			plan.Resolved = append(plan.Resolved, ResolvedEntity{
				Kind: kind, ID: entity.ID, Label: entity.Label, Path: entity.SiteRoot,
			})
			continue
		}
		plan.Databases = append(plan.Databases, entity.ID)
		plan.Resolved = append(plan.Resolved, ResolvedEntity{
			Kind: kind, ID: entity.ID, Label: entity.Label, Engine: entity.Engine,
		})
	}
	return plan, nil
}

// EntityRef 是 create 入参里的一条实体勾选。
type EntityRef struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}
