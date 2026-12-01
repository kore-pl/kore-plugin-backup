// Package backupop 实现 backup 插件的方法面：真实 tar+gzip 打包、恢复、校验，
// 以及路径白名单、上限与结构化结果。本包不调用任何外部 tar/gzip 命令，
// 全部使用标准库 archive/tar + compress/gzip，避免 shell 注入与版本差异。
package backupop

import (
	"fmt"
	"strings"
	"time"
)

const (
	// DefaultMaxBytes 是单次备份写入的未压缩内容上限：2 GiB。
	DefaultMaxBytes int64 = 2 << 30
	// DefaultMaxEntries 是单次备份的条目上限：100 万。
	DefaultMaxEntries = 1_000_000
	// MaxEntryBytes 是恢复时单条目上限：2 GiB。
	MaxEntryBytes int64 = 2 << 30
	// MaxEntryNameLen 是恢复时单条目路径长度上限：4096 字节。
	MaxEntryNameLen = 4096
	// MaxNameLen 是备份 name 的长度上限。
	MaxNameLen = 128
)

// DefaultAllowRoots 是 KORE_BACKUP_ALLOW_ROOTS 缺省时的白名单根目录。
var DefaultAllowRoots = []string{"/var/www", "/etc/kore", "/home"}

// criticalDirs 是无论白名单如何配置都拒绝的系统关键目录（含其子目录）。
var criticalDirs = []string{"/proc", "/sys", "/dev", "/run"}

// FaultKind 标识一次故障注入的类别。
type FaultKind string

const (
	FaultNone    FaultKind = ""
	FaultKill    FaultKind = "kill"
	FaultTimeout FaultKind = "timeout"
	FaultDisk    FaultKind = "disk"
	FaultCgroup  FaultKind = "cgroup"
)

// FaultError 是执行面注入的故障错误，Call 将其映射为协议错误码。
type FaultError struct {
	Kind    FaultKind
	Message string
}

// Error 实现 error 接口，输出 "<类别>: <说明>"。
func (e *FaultError) Error() string { return fmt.Sprintf("%s: %s", e.Kind, e.Message) }

// NewFaultError 构造给定类别的故障错误。
func NewFaultError(kind FaultKind, message string) *FaultError {
	return &FaultError{Kind: kind, Message: message}
}

// ErrKind 是执行面业务错误的语义类别，classify 将其映射为协议错误码。
type ErrKind string

const (
	ErrInvalid     ErrKind = "invalid"
	ErrNotFound    ErrKind = "notfound"
	ErrConflict    ErrKind = "conflict"
	ErrInternal    ErrKind = "internal"
	ErrUnsupported ErrKind = "unsupported"
	// ErrUpstream 表示外部依赖（mysqldump 等）执行失败，映射为协议 E_UPSTREAM。
	ErrUpstream ErrKind = "upstream"
)

// OpError 是执行面返回的可分类业务错误；Message 不得包含宿主绝对路径。
type OpError struct {
	Kind    ErrKind
	Message string
}

// Error 实现 error 接口。
func (e *OpError) Error() string { return string(e.Kind) + ": " + e.Message }

func newOpError(kind ErrKind, message string) *OpError {
	return &OpError{Kind: kind, Message: message}
}

// Options 是一次方法调用的运行期配置：备份目录、路径白名单、db 维度连接与上限。
type Options struct {
	// Dir 是备份包与 sidecar 的落盘目录（KORE_BACKUP_DIR）。
	Dir string
	// AllowRoots 是允许备份/恢复的根目录白名单。
	AllowRoots []string
	// DB 是 db 维度（mysqldump/pg_dump）的连接配置；凭据只经环境变量传给子进程。
	DB MySQLConfig
	// PG 是 PostgreSQL 维度的连接配置（db-postgres 目标）。
	PG EngineConfig
	// StateDir 是插件状态目录（KORE_STATE_DIR）：实体维度据此定位 site / db 插件的
	// 清单与配置（只读）。为空时实体探测如实报告「无法定位」。
	StateDir string
	// MaxBytes / MaxEntries 覆盖默认上限（0 表示用默认值，测试用）。
	MaxBytes   int64
	MaxEntries int
}

// engineConfig 返回给定引擎的连接配置：mysql 用 DB，postgres 用 PG。
func (o Options) engineConfig(engine string) EngineConfig {
	if engine == EnginePostgres {
		cfg := o.PG
		cfg.Engine = EnginePostgres
		if strings.TrimSpace(cfg.DumpBin) == "" {
			cfg.DumpBin = "pg_dump"
		}
		if strings.TrimSpace(cfg.ClientBin) == "" {
			cfg.ClientBin = "psql"
		}
		if cfg.Port == 0 {
			cfg.Port = 5432
		}
		return cfg
	}
	return EngineConfig{
		Engine:    EngineMySQL,
		Host:      o.DB.Host,
		Port:      o.DB.Port,
		User:      o.DB.User,
		Password:  o.DB.Password,
		DumpBin:   o.DB.DumpBin,
		ClientBin: engineClientBin(o.DB.DumpBin),
	}
}

// MySQLConfig 是 db 维度的连接与客户端配置。
// Password 只在 config.json（0600）里落盘，绝不进 argv、日志或方法结果。
type MySQLConfig struct {
	Host     string
	Port     int
	User     string
	Password string
	DumpBin  string
}

// DBSpec 是 db 维度要导出的库。
type DBSpec struct {
	// Database 是库名（标识符白名单：字母数字下划线美元连字符，≤64）。
	Database string
	// Engine 是引擎：mysql / postgres（空串按 mysql）。
	Engine string
}

// CreateSpec 是执行面收到的打包任务：路径与 exclude 均已在 Call 内校验。
type CreateSpec struct {
	Dir         string
	Name        string
	Paths       []string
	Exclude     []string
	Compression string // gzip | none
	MaxBytes    int64
	MaxEntries  int
	// Dimensions 是显式声明的备份维度（site / db 的组合）。
	Dimensions []string
	// DBs 是要导出的库（非空时逐个导出再打进归档，归档内路径见 archiveRelFor）。
	DBs []DBSpec
	// DBConfig 是 MySQL 连接配置；Password 只经 MYSQL_PWD 传给子进程。
	DBConfig MySQLConfig
	// PGConfig 是 PostgreSQL 连接配置；Password 只经 PGPASSWORD 传给子进程。
	PGConfig EngineConfig
	// Entities 是本次实际备份的实体清单（写进 meta，供恢复侧展示影响面）。
	Entities []ResolvedEntity
	// Progress 是真实进度回调（已写条目数与未压缩字节数），可为 nil；
	// 只在确有进展时被调用，不伪造百分比。
	Progress func(entries int, bytes int64)
}

// CreateData 是打包结果；DurationMS 由 Call 统一计时回填。
type CreateData struct {
	ID        string `json:"id"`
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes"`
	// UncompressedBytes 是写入 tar 的未压缩内容字节数（真实进度分母）。
	UncompressedBytes int64    `json:"uncompressed_bytes"`
	Entries           int      `json:"entries"`
	SHA256            string   `json:"sha256"`
	CreatedAt         string   `json:"created_at"`
	DurationMS        int64    `json:"duration_ms"`
	Skipped           []string `json:"skipped"`
	Warnings          []string `json:"warnings"`
	// Dimensions 回显本次实际备份的维度。
	Dimensions []string `json:"dimensions"`
	// Preset 回显本次使用的预设 id；纯自定义调用为空。
	Preset string `json:"preset,omitempty"`
	// Stages 是真实分阶段耗时（db_dump / pack），不是伪进度。
	Stages []JobStage `json:"stages"`
	// Job 是本任务的持久化作业记录（状态机与真实计数），由 Call 回填。
	Job *JobRecord `json:"job,omitempty"`
}

// RestoreSpec 是执行面收到的恢复任务：TargetDir 已解析为白名单内的绝对路径。
//
// 三个维度可以组合：文件（TargetDir + Paths）、数据库（Databases）、站点（Sites）。
type RestoreSpec struct {
	Dir       string
	ID        string
	TargetDir string
	Paths     []string
	// Databases 是要还库的目标库（空串表示沿用备份里的库名）。
	Databases []RestoreDatabase
	// Sites 是要按站点实体恢复的站点（走 site 受控通道）。
	Sites []RestoreSite
	// Snapshot 为 true 时，还库前先把当前库导出成一份快照备份。
	Snapshot bool
	// Plan 是预检结果（Call 层已算好，执行面不再重复探测）。
	Plan *RestorePlan
	// AllowRoots 是执行期用的路径白名单（Call 层填充，站点恢复时复核根目录）。
	AllowRoots []string
	// DBConfig / PGConfig 是还库用的连接配置（Call 层从 Options 复制）。
	DBConfig MySQLConfig
	PGConfig EngineConfig
	// Progress 是真实进度回调（阶段名 + 已完成步数），可为 nil。
	Progress func(stage string, done int)
}

// engineConfig 返回给定引擎的连接配置（与 Options.engineConfig 同口径）。
func (s RestoreSpec) engineConfig(engine string) EngineConfig {
	if engine == EnginePostgres {
		cfg := s.PGConfig
		cfg.Engine = EnginePostgres
		if strings.TrimSpace(cfg.DumpBin) == "" {
			cfg.DumpBin = "pg_dump"
		}
		if strings.TrimSpace(cfg.ClientBin) == "" {
			cfg.ClientBin = "psql"
		}
		if cfg.Port == 0 {
			cfg.Port = 5432
		}
		return cfg
	}
	return EngineConfig{
		Engine:    EngineMySQL,
		Host:      s.DBConfig.Host,
		Port:      s.DBConfig.Port,
		User:      s.DBConfig.User,
		Password:  s.DBConfig.Password,
		DumpBin:   s.DBConfig.DumpBin,
		ClientBin: engineClientBin(s.DBConfig.DumpBin),
	}
}

// RestoreDatabase 是一个要还原的库。
//
// 全部字段带显式 json tag：这份结构同时是 plan_only 的响应体（前端按 source/engine
// 渲染「将覆盖什么」），漏 tag 会让前端拿到 Source/Engine 这类大写键而读不出值。
type RestoreDatabase struct {
	// Source 是备份内的库名。
	Source string `json:"source"`
	// Target 是恢复到的库名（空表示与 Source 相同）。
	Target string `json:"target"`
	// Engine 是引擎（mysql / postgres）。
	Engine string `json:"engine"`
	// ArchivePath 是备份内该库导出的归档相对路径。
	ArchivePath string `json:"archive_path"`
	// Exists 表示目标库当前是否已存在（预检结果）。
	Exists bool `json:"exists"`
	// Tables 是备份侧记录的表数。
	Tables int `json:"tables"`
	// KeyTables 是备份侧记录的关键表行数（恢复后逐项比对）。
	KeyTables []TableRows `json:"key_tables"`
}

// RestoreSite 是一个要按站点实体恢复的站点（plan_only 的响应体之一）。
type RestoreSite struct {
	// Domain 是站点域名。
	Domain string `json:"domain"`
	// Root 是站点根目录。
	Root string `json:"root"`
	// ArchivePath 是备份内站点目录的归档前缀。
	ArchivePath string `json:"archive_path"`
}

// RestoreData 是恢复结果；Failed 记录未被任何条目命中的过滤路径。
type RestoreData struct {
	ID              string   `json:"id"`
	RestoredEntries int      `json:"restored_entries"`
	TargetDir       string   `json:"target_dir"`
	Failed          []string `json:"failed"`
	DurationMS      int64    `json:"duration_ms"`
	// Databases 是逐库还原结果与回读校验。
	Databases []DatabaseRestoreResult `json:"databases"`
	// Sites 是逐站点恢复结果与状态回读。
	Sites []SiteRestoreResult `json:"sites"`
	// Snapshot 是恢复前快照（还库前自动做，可用于回滚）。
	Snapshot *SnapshotResult `json:"snapshot,omitempty"`
	// RolledBack 表示失败后已用快照回滚目标库。
	RolledBack bool `json:"rolled_back"`
	// RollbackReason 说明为何回滚/未能回滚。
	RollbackReason string `json:"rollback_reason,omitempty"`
	// Steps 是真实执行步骤（预检 → 快照 → 导入 → 回读），供前端展示。
	Steps []RestoreStep `json:"steps"`
	// Hint 是失败时的下一步（可读、可执行）。
	Hint string `json:"hint,omitempty"`
}

// DatabaseRestoreResult 是单库还原结果。
type DatabaseRestoreResult struct {
	// Database 是目标库名。
	Database string `json:"database"`
	// Source 是备份内库名。
	Source string `json:"source"`
	// Engine 是引擎。
	Engine string `json:"engine"`
	// OK 表示导入与回读都通过。
	OK bool `json:"ok"`
	// Imported 表示导入阶段已成功（回读失败时仍为 true）。
	Imported bool `json:"imported"`
	// TablesBefore / TablesAfter 是目标库恢复前后表数。
	TablesBefore int `json:"tables_before"`
	TablesAfter  int `json:"tables_after"`
	// ExpectedTables 是备份元数据记录的表数（0 表示备份没记录）。
	ExpectedTables int `json:"expected_tables"`
	// KeyTables 是逐表行数比对结果。
	KeyTables []TableRowsCheck `json:"key_tables"`
	// RowsVerified 表示行数比对是否通过（备份无元数据时为 false 且 Detail 说明）。
	RowsVerified bool `json:"rows_verified"`
	// Detail 是人话结论（回读一致 / 差在哪）。
	Detail string `json:"detail"`
	// Error 是失败原因（可读，不含密码）。
	Error string `json:"error,omitempty"`
}

// TableRowsCheck 是一张表恢复前后的行数比对。
type TableRowsCheck struct {
	Table    string `json:"table"`
	Expected int64  `json:"expected"`
	Actual   int64  `json:"actual"`
	OK       bool   `json:"ok"`
}

// SiteRestoreResult 是单站点恢复结果。
type SiteRestoreResult struct {
	Domain string `json:"domain"`
	Root   string `json:"root"`
	// FilesRestored 是解出的文件/目录条目数。
	FilesRestored int `json:"files_restored"`
	// ConfigSynced 表示站点配置已按受控通道重建/校验。
	ConfigSynced bool `json:"config_synced"`
	// Enabled 是回读到的站点启用状态。
	Enabled bool `json:"enabled"`
	// HTTPStatus 是回读到的 HTTP 状态码（0 表示未探测）。
	HTTPStatus int `json:"http_status"`
	// OK 表示文件、配置与可用性回读都通过。
	OK bool `json:"ok"`
	// Detail 是人话结论。
	Detail string `json:"detail"`
	// Error 是失败原因。
	Error string `json:"error,omitempty"`
}

// SnapshotResult 是恢复前快照（可用于回滚）。
type SnapshotResult struct {
	// ID 是快照备份 id（可直接再用 backup.restore 回滚）。
	ID string `json:"id"`
	// Databases 是快照覆盖的库。
	Databases []string `json:"databases"`
	// SizeBytes 是快照包大小。
	SizeBytes int64 `json:"size_bytes"`
	// CreatedAt 是快照创建时间。
	CreatedAt string `json:"created_at"`
	// Error 是快照失败原因（快照失败时不进入导入阶段）。
	Error string `json:"error,omitempty"`
}

// RestoreStep 是一条真实执行步骤。
type RestoreStep struct {
	Name       string `json:"name"`
	Label      string `json:"label"`
	OK         bool   `json:"ok"`
	DurationMS int64  `json:"duration_ms"`
	Detail     string `json:"detail,omitempty"`
}

// BackupInfo 是 backup.list 的一条备份索引信息。
type BackupInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	CreatedAt   string `json:"created_at"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256,omitempty"`
	Entries     int    `json:"entries,omitempty"`
	Compression string `json:"compression,omitempty"`
	Corrupted   bool   `json:"corrupted"`
	// Managed 表示该包带本插件签发的 .meta.json + 匹配的 .sha256 sidecar；
	// 保留策略只删除 Managed=true 的包，手工放入的外来包一律不动。
	Managed bool `json:"managed"`
	// Dimensions 是备份声明的维度（site / db），前端据此显示「备了什么」。
	Dimensions []string `json:"dimensions"`
	// Entities 是备份覆盖的实体（站点 / 数据库）：列表行直接显示实体类型与标识。
	Entities []ResolvedEntity `json:"entities"`
	// Databases 是逐库元数据（库名 / 引擎 / 表数），列表行显示「含 N 个数据库」。
	Databases []DatabaseMeta `json:"databases"`
}

// RetentionItem 是保留策略将要删除（或已删除）的一份备份。
type RetentionItem struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
	SizeBytes int64  `json:"size_bytes"`
}

// RetentionProtected 是被保留策略跳过、未删除的备份及原因。
type RetentionProtected struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// RetentionData 是 backup.retention 的结构化结果。
//
// dry_run=true 时 Deleted 是"将被删除"的清单，磁盘不变；
// FreedBytes 是删除（或预计释放）的压缩包字节数之和。
type RetentionData struct {
	Kept       int                  `json:"kept"`
	Deleted    []RetentionItem      `json:"deleted"`
	FreedBytes int64                `json:"freed_bytes"`
	DryRun     bool                 `json:"dry_run"`
	Protected  []RetentionProtected `json:"protected"`
	// Preset 回显保留策略预设 id；纯自定义 keep 调用为空。
	Preset string `json:"preset,omitempty"`
	// Schedule 是预设推荐的内核任务 cron（前端据此创建定时任务）。
	Schedule string `json:"schedule,omitempty"`
}

// StatsNameBucket 是按备份 name 汇总的一行。
type StatsNameBucket struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
	Bytes int64  `json:"bytes"`
}

// StatsData 是 backup.stats 的结构化结果。
type StatsData struct {
	TotalCount int               `json:"total_count"`
	TotalBytes int64             `json:"total_bytes"`
	Oldest     *string           `json:"oldest"`
	Newest     *string           `json:"newest"`
	ByName     []StatsNameBucket `json:"by_name"`
}

// ListResult 是 backup.list 的结构化结果。
type ListResult struct {
	Backups    []BackupInfo `json:"backups"`
	Count      int          `json:"count"`
	DurationMS int64        `json:"duration_ms"`
}

// DeleteResult 是 backup.delete 的结构化结果。
type DeleteResult struct {
	ID         string `json:"id"`
	Deleted    bool   `json:"deleted"`
	DurationMS int64  `json:"duration_ms"`
}

// VerifyData 是 backup.verify 的完整校验结果。
type VerifyData struct {
	ID string `json:"id"`
	// OK 是全部检查项通过的汇总；任一项失败即 false。
	OK bool `json:"ok"`
	// Checks 是逐项检查结果（exists / size / sha256 / readable / entries），失败项 detail 说明坏在哪。
	Checks []VerifyCheck `json:"checks"`
	// Legacy 表示旧备份没有记录 sha256，已降级为仅检查可读性（此时仍可能 OK=true）。
	Legacy            bool   `json:"legacy"`
	Entries           int    `json:"entries"`
	SizeBytes         int64  `json:"size_bytes"`
	UncompressedBytes int64  `json:"uncompressed_bytes"`
	SHA256            string `json:"sha256"`
	SidecarSHA256     string `json:"sidecar_sha256,omitempty"`
	SHAMatch          bool   `json:"sha_match"`
	Corrupted         bool   `json:"corrupted"`
	CreatedAt         string `json:"created_at"`
	DurationMS        int64  `json:"duration_ms"`
}

// VerifyCheck 是 backup.verify 的单条检查结果。
type VerifyCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// RestorePlanner 是可选的「识别备份能恢复什么」能力。
//
// 真实执行面从归档 + meta 读；故障注入执行面实现它，才能在还库前就把注入的故障
// 按原有错误码暴露出来（不跳过识别阶段，也不把识别绕开）。
type RestorePlanner interface {
	Plan(dir, id string) (RestorePlan, error)
}

// Executor 是备份操作的执行面；nil 时使用真实文件系统实现（realFS）。
type Executor interface {
	Create(spec CreateSpec) (CreateData, error)
	List(dir string) ([]BackupInfo, error)
	Restore(spec RestoreSpec) (RestoreData, error)
	Delete(dir, id string) error
	Verify(dir, id string) (VerifyData, error)
	Download(spec DownloadSpec) (DownloadData, error)
	Upload(spec UploadSpec) (UploadData, error)
}

// metaFile 是 <archive>.meta.json 的落盘结构。
//
// 0.7.0 起新增 dimensions / entities / databases：备份「备了哪些实体、哪些库、
// 每库多少张表多少行」必须落盘，恢复侧才能回读比对（没有元数据就只能报告
// 「未记录」，不能假装校验通过）。
type metaFile struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	CreatedAt   string   `json:"created_at"`
	Entries     int      `json:"entries"`
	SizeBytes   int64    `json:"size_bytes"`
	SHA256      string   `json:"sha256"`
	Compression string   `json:"compression"`
	Dimensions  []string `json:"dimensions,omitempty"`
	// Entities 是备份覆盖的实体（站点 / 数据库）。
	Entities []ResolvedEntity `json:"entities,omitempty"`
	// Databases 是逐库元数据：库名、引擎、归档内路径、表数与关键表行数。
	Databases []DatabaseMeta `json:"databases,omitempty"`
}

// DatabaseMeta 是一个库在备份里的元数据（恢复侧回读比对的依据）。
type DatabaseMeta struct {
	Database string `json:"database"`
	Engine   string `json:"engine"`
	// ArchivePath 是该库导出在归档内的相对路径。
	ArchivePath string `json:"archive_path"`
	// SizeBytes 是导出文件字节数。
	SizeBytes int64 `json:"size_bytes"`
	// Tables 是导出时库内表数（0 表示未能统计）。
	Tables int `json:"tables"`
	// KeyTables 是导出时若干关键表的精确行数。
	KeyTables []TableRows `json:"key_tables"`
	// StatsError 是统计失败原因（统计失败不阻断备份，但必须如实记录）。
	StatsError string `json:"stats_error,omitempty"`
}

// orderedDatabaseMeta 按入参顺序输出元数据（缺统计的项仍要出现，只是表数为 0）。
//
// 顺序稳定是契约的一部分：前端与恢复侧都按这个顺序展示「备份了哪些库」。
func orderedDatabaseMeta(specs []DBSpec, byName map[string]DatabaseMeta) []DatabaseMeta {
	out := make([]DatabaseMeta, 0, len(specs))
	for _, spec := range specs {
		engine, _ := NormalizeEngine(spec.Engine)
		item, ok := byName[spec.Database]
		if !ok {
			item = DatabaseMeta{
				Database:    spec.Database,
				Engine:      engine,
				ArchivePath: archiveRelFor(engine, spec.Database),
				KeyTables:   []TableRows{},
			}
		}
		if item.KeyTables == nil {
			item.KeyTables = []TableRows{}
		}
		out = append(out, item)
	}
	return out
}

// parsedTime 返回可比较的创建时间；解析失败时返回零值（排序时排最后）。
func parsedTime(raw string) time.Time {
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}
	}
	return t
}
