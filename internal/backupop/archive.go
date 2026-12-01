package backupop

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// realFS 是 Executor 的真实实现：archive/tar + compress/gzip 全部走标准库。
type realFS struct{}

// Create 遍历 paths 真实打包：保留相对路径、模式、mtime、uid/gid，
// 不跟随符号链接（记 TypeSymlink）；边写边算压缩后文件 sha256。
//
// db 维度先 mysqldump 到 <备份目录>/.stage-<id>/db/<database>.sql，再以
// db/<database>.sql 打进归档；无论成功失败都删除 staging。
func (realFS) Create(spec CreateSpec) (CreateData, error) {
	if err := os.MkdirAll(spec.Dir, 0o700); err != nil {
		return CreateData{}, newOpError(ErrInternal, "创建备份目录失败: "+err.Error())
	}
	now := time.Now().UTC()
	id := spec.Name + "-" + now.Format("20060102T150405Z")
	ext := ".tar.gz"
	if spec.Compression == "none" {
		ext = ".tar"
	}
	archivePath := filepath.Join(spec.Dir, id+ext)

	var stages []JobStage
	staged := make([]stagedFile, 0, len(spec.DBs))
	dbMeta := make(map[string]DatabaseMeta, len(spec.DBs))
	if len(spec.DBs) > 0 {
		stagingRoot := filepath.Join(spec.Dir, dbStagingPrefix+id)
		defer func() { _ = os.RemoveAll(stagingRoot) }()
		if err := os.MkdirAll(stagingRoot, 0o700); err != nil {
			return CreateData{}, newOpError(ErrInternal, "创建导出临时目录失败: "+err.Error())
		}
		for _, db := range spec.DBs {
			engine, perr := NormalizeEngine(db.Engine)
			if perr != nil {
				return CreateData{}, newOpError(ErrInvalid, perr.Message)
			}
			cfg := spec.DBConfig
			engineCfg := EngineConfig{
				Engine: engine, Host: cfg.Host, Port: cfg.Port, User: cfg.User,
				Password: cfg.Password, DumpBin: cfg.DumpBin, ClientBin: engineClientBin(cfg.DumpBin),
			}
			if engine == EnginePostgres {
				engineCfg = spec.PGConfig
				engineCfg.Engine = EnginePostgres
				if strings.TrimSpace(engineCfg.DumpBin) == "" {
					engineCfg.DumpBin = "pg_dump"
				}
				if strings.TrimSpace(engineCfg.ClientBin) == "" {
					engineCfg.ClientBin = "psql"
				}
			}
			// 导出前先采集可比对统计（表数 / 关键表精确行数）；统计失败不阻断备份，
			// 但必须如实写进元数据——恢复侧据此判断「有没有依据回读比对」。
			stats, statsErr := QueryDatabaseStats(engineCfg, db.Database)
			file, stage, err := dumpDatabase(engineCfg, db, stagingRoot, spec.Progress)
			if err != nil {
				return CreateData{}, err
			}
			dbMeta[db.Database] = DatabaseMeta{
				Database: db.Database, Engine: engine, ArchivePath: file.rel,
				SizeBytes: file.size, Tables: stats.Tables, KeyTables: stats.KeyTables,
			}
			if dbMeta[db.Database].KeyTables == nil {
				dbMeta[db.Database] = DatabaseMeta{
					Database: db.Database, Engine: engine, ArchivePath: file.rel,
					SizeBytes: file.size, Tables: stats.Tables, KeyTables: []TableRows{},
				}
			}
			if statsErr != nil {
				item := dbMeta[db.Database]
				item.StatsError = statsErr.Error()
				dbMeta[db.Database] = item
			}
			staged = append(staged, file)
			stages = append(stages, stage)
		}
	}

	file, err := os.OpenFile(archivePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return CreateData{}, newOpError(ErrConflict, "同名备份 id 已存在，请稍后重试")
		}
		return CreateData{}, newOpError(ErrInternal, "创建备份包失败: "+err.Error())
	}
	committed := false
	defer func() {
		_ = file.Close()
		if !committed {
			_ = os.Remove(archivePath)
			_ = os.Remove(archivePath + ".sha256")
			_ = os.Remove(archivePath + ".meta.json")
		}
	}()

	hasher := sha256.New()
	sink := io.MultiWriter(file, hasher)
	var compressor *gzip.Writer
	if spec.Compression == "gzip" {
		compressor = gzip.NewWriter(sink)
		sink = compressor
	}
	writer := tar.NewWriter(sink)

	maxBytes := spec.MaxBytes
	if maxBytes <= 0 || maxBytes > DefaultMaxBytes {
		maxBytes = DefaultMaxBytes
	}
	maxEntries := spec.MaxEntries
	if maxEntries <= 0 || maxEntries > DefaultMaxEntries {
		maxEntries = DefaultMaxEntries
	}
	builder := &archiveBuilder{
		exclude:    spec.Exclude,
		maxBytes:   maxBytes,
		maxEntries: maxEntries,
		seen:       make(map[string]struct{}),
		skipped:    []string{},
		warnings:   []string{},
		progress:   spec.Progress,
	}
	packStarted := time.Now()
	if len(spec.Paths) > 0 {
		if err := builder.addAll(writer, spec.Paths); err != nil {
			return CreateData{}, err
		}
	}
	for _, item := range staged {
		if err := builder.addStaged(writer, item.path, item.rel, item.size); err != nil {
			return CreateData{}, err
		}
	}
	if builder.entries == 0 {
		return CreateData{}, newOpError(ErrInvalid, builder.zeroEntriesMessage())
	}
	if err := writer.Close(); err != nil {
		return CreateData{}, newOpError(ErrInternal, "收尾 tar 失败: "+err.Error())
	}
	if compressor != nil {
		if err := compressor.Close(); err != nil {
			return CreateData{}, newOpError(ErrInternal, "收尾 gzip 失败: "+err.Error())
		}
	}
	if err := file.Sync(); err != nil {
		return CreateData{}, newOpError(ErrInternal, "落盘备份包失败: "+err.Error())
	}
	info, err := file.Stat()
	if err != nil {
		return CreateData{}, newOpError(ErrInternal, "读取备份包大小失败: "+err.Error())
	}
	if err := file.Close(); err != nil {
		return CreateData{}, newOpError(ErrInternal, "关闭备份包失败: "+err.Error())
	}
	packFinished := time.Now()
	stages = append(stages, JobStage{
		Name:       "pack",
		StartedAt:  packStarted.UTC().Format(time.RFC3339),
		FinishedAt: packFinished.UTC().Format(time.RFC3339),
		DurationMS: packFinished.Sub(packStarted).Milliseconds(),
		Entries:    builder.entries,
		Bytes:      builder.bytes,
	})
	sum := hex.EncodeToString(hasher.Sum(nil))
	createdAt := now.Format(time.RFC3339)

	meta := metaFile{
		ID:          id,
		Name:        spec.Name,
		CreatedAt:   createdAt,
		Entries:     builder.entries,
		SizeBytes:   info.Size(),
		SHA256:      sum,
		Compression: spec.Compression,
		Dimensions:  spec.Dimensions,
		Entities:    spec.Entities,
		Databases:   orderedDatabaseMeta(spec.DBs, dbMeta),
	}
	if err := writeSidecars(archivePath, meta); err != nil {
		return CreateData{}, newOpError(ErrInternal, "写入 sidecar 失败: "+err.Error())
	}
	committed = true
	return CreateData{
		ID:                id,
		Path:              archivePath,
		SizeBytes:         info.Size(),
		UncompressedBytes: builder.bytes,
		Entries:           builder.entries,
		SHA256:            sum,
		CreatedAt:         createdAt,
		Skipped:           builder.skipped,
		Warnings:          builder.warnings,
		Dimensions:        spec.Dimensions,
		Stages:            stages,
	}, nil
}

// archiveBuilder 累积一次打包的条目数、未压缩字节数与跳过/告警信息。
type archiveBuilder struct {
	exclude    []string
	maxBytes   int64
	maxEntries int
	entries    int
	bytes      int64
	seen       map[string]struct{}
	skipped    []string
	warnings   []string
	// permissionSkips 记录因权限不足（EACCES）被跳过的源文件数，零条目时给「怎么办」提示。
	permissionSkips int
	// progress 是真实进度回调（条目数、未压缩字节数）；nil 表示不关心。
	progress func(entries int, bytes int64)
}

// addAll 按给定顺序遍历全部源路径，最终至少要求一个条目。
func (b *archiveBuilder) addAll(writer *tar.Writer, roots []string) error {
	for _, root := range roots {
		if err := b.addPath(writer, root); err != nil {
			return err
		}
	}
	return nil
}

// addPath 遍历一个源路径；符号链接只记录链接自身，不递归目标。
func (b *archiveBuilder) addPath(writer *tar.Writer, root string) error {
	base := archiveBase(root)
	return filepath.WalkDir(root, func(current string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			rel := relativeName(base, current)
			b.skip(rel, "无法访问，已跳过")
			if entry != nil && entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel := relativeName(base, current)
		if rel == "" {
			return nil
		}
		if b.excluded(rel) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if _, ok := b.seen[rel]; ok {
			b.skip(rel, "重复条目，已跳过")
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			b.skip(rel, "读取元信息失败，已跳过")
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case info.IsDir():
			return b.writeDir(writer, rel, info)
		case info.Mode().IsRegular():
			return b.writeFile(writer, current, rel, info)
		case info.Mode()&os.ModeSymlink != 0:
			return b.writeSymlink(writer, current, rel, info)
		default:
			b.skip(rel, "非常规文件（设备/FIFO/socket），已跳过")
			return nil
		}
	})
}

// writeDir 写入目录条目。
func (b *archiveBuilder) writeDir(writer *tar.Writer, rel string, info fs.FileInfo) error {
	header, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return newOpError(ErrInternal, "构造目录头失败: "+err.Error())
	}
	name := rel
	if !strings.HasSuffix(name, "/") {
		name += "/"
	}
	header.Name = name
	header.Uid, header.Gid = fileOwner(info)
	header.Format = tar.FormatPAX
	clearVolatileTimes(header)
	if err := b.writeHeader(writer, header); err != nil {
		return err
	}
	b.seen[rel] = struct{}{}
	b.report()
	return nil
}

// writeFile 写入常规文件内容；先打开源文件再写头，避免「头已写但内容读不出」的半包。
func (b *archiveBuilder) writeFile(writer *tar.Writer, current, rel string, info fs.FileInfo) error {
	file, err := os.Open(current)
	if err != nil {
		reason := "打开文件失败，已跳过"
		if errors.Is(err, fs.ErrPermission) {
			// 区分权限不足与其他打开失败，零条目时据此给可操作建议。
			b.permissionSkips++
			reason = "权限不足，已跳过（" + err.Error() + "）"
		}
		b.skip(rel, reason)
		return nil
	}
	defer func() { _ = file.Close() }()

	if info.Size() > b.maxBytes-b.bytes {
		return newOpError(ErrInvalid, fmt.Sprintf("备份内容超过单次 %d 字节上限，已中止并删除半成品", b.maxBytes))
	}
	header, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return newOpError(ErrInternal, "构造文件头失败: "+err.Error())
	}
	header.Name = rel
	header.Uid, header.Gid = fileOwner(info)
	header.Format = tar.FormatPAX
	clearVolatileTimes(header)
	if err := b.writeHeader(writer, header); err != nil {
		return err
	}
	written, err := io.CopyN(writer, file, info.Size())
	if err != nil {
		// 带底层 errno（如 disk quota exceeded / no space left）与「怎么办」；
		// 剥掉 PathError 的宿主绝对路径，避免泄露目录布局。
		return newOpError(ErrInternal, fmt.Sprintf("读取文件内容失败（已写 %d 字节，底层错误: %s）；请检查磁盘剩余空间与文件读取权限后重试", written, errnoText(err)))
	}
	b.bytes += written
	b.seen[rel] = struct{}{}
	b.report()
	return nil
}

// writeSymlink 写入符号链接条目，不跟随目标。
func (b *archiveBuilder) writeSymlink(writer *tar.Writer, current, rel string, info fs.FileInfo) error {
	target, err := os.Readlink(current)
	if err != nil {
		b.skip(rel, "读取符号链接失败，已跳过")
		return nil
	}
	header, err := tar.FileInfoHeader(info, target)
	if err != nil {
		return newOpError(ErrInternal, "构造符号链接头失败: "+err.Error())
	}
	header.Name = rel
	header.Uid, header.Gid = fileOwner(info)
	header.Format = tar.FormatPAX
	clearVolatileTimes(header)
	if err := b.writeHeader(writer, header); err != nil {
		return err
	}
	b.seen[rel] = struct{}{}
	b.report()
	return nil
}

// writeHeader 在写入前检查条目上限。
func (b *archiveBuilder) writeHeader(writer *tar.Writer, header *tar.Header) error {
	if b.entries >= b.maxEntries {
		return newOpError(ErrInvalid, fmt.Sprintf("备份条目数超过单次 %d 上限，已中止并删除半成品", b.maxEntries))
	}
	if err := writer.WriteHeader(header); err != nil {
		return newOpError(ErrInternal, "写入 tar 头失败: "+err.Error())
	}
	b.entries++
	return nil
}

// addStaged 把已导出的 db 文件按指定归档内路径写入，并计入字节上限。
func (b *archiveBuilder) addStaged(writer *tar.Writer, hostPath, rel string, size int64) error {
	if _, ok := b.seen[rel]; ok {
		return newOpError(ErrConflict, "归档内路径冲突: "+rel)
	}
	if size > b.maxBytes-b.bytes {
		return newOpError(ErrInvalid, fmt.Sprintf("备份内容超过单次 %d 字节上限，已中止并删除半成品", b.maxBytes))
	}
	file, err := os.Open(hostPath)
	if err != nil {
		return newOpError(ErrInternal, "打开导出文件失败: "+err.Error())
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return newOpError(ErrInternal, "读取导出文件信息失败: "+err.Error())
	}
	header, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return newOpError(ErrInternal, "构造导出文件头失败: "+err.Error())
	}
	header.Name = rel
	header.Uid, header.Gid = 0, 0
	header.Format = tar.FormatPAX
	if err := b.writeHeader(writer, header); err != nil {
		return err
	}
	written, err := io.CopyN(writer, file, info.Size())
	if err != nil {
		return newOpError(ErrInternal, fmt.Sprintf("读取导出文件失败（已写 %d 字节）", written))
	}
	b.bytes += written
	b.seen[rel] = struct{}{}
	b.report()
	return nil
}

// report 把真实进度回调给调用方（是否落盘由上层节流）。
func (b *archiveBuilder) report() {
	if b.progress != nil {
		b.progress(b.entries, b.bytes)
	}
}

// excluded 判定相对路径是否命中 exclude glob（同时匹配完整相对路径与 basename）。
func (b *archiveBuilder) excluded(rel string) bool {
	for _, pattern := range b.exclude {
		if matched, _ := filepath.Match(pattern, rel); matched {
			return true
		}
		if matched, _ := filepath.Match(pattern, path.Base(rel)); matched {
			return true
		}
	}
	return false
}

// skip 记录被跳过的条目与原因。
func (b *archiveBuilder) skip(rel, reason string) {
	if rel != "" {
		b.skipped = append(b.skipped, rel)
		b.warnings = append(b.warnings, reason+": "+rel)
	}
}

// relativeName 计算相对父目录的斜杠路径；"." 归一为空串（不写根条目）。
func relativeName(base, current string) string {
	rel, err := filepath.Rel(base, current)
	if err != nil || rel == "." {
		return ""
	}
	return filepath.ToSlash(rel)
}

// clearVolatileTimes 丢弃 atime/ctime：读取源目录本身会刷新 atime，
// 若写入 PAX 头会让相同源两次打包的 sha256 不稳定；只保留 mtime。
func clearVolatileTimes(header *tar.Header) {
	header.AccessTime = time.Time{}
	header.ChangeTime = time.Time{}
}

// writeSidecars 原子写入 .sha256 与 .meta.json，权限均为 0600。
func writeSidecars(archivePath string, meta metaFile) error {
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if err := atomicWrite(archivePath+".meta.json", append(data, '\n')); err != nil {
		return err
	}
	line := fmt.Sprintf("%s  %s\n", meta.SHA256, filepath.Base(archivePath))
	return atomicWrite(archivePath+".sha256", []byte(line))
}

// atomicWrite 用同目录临时文件 + rename 写 0600 文件，避免半截 sidecar。
func atomicWrite(target string, content []byte) error {
	temp, err := os.CreateTemp(filepath.Dir(target), "."+filepath.Base(target)+".tmp-*")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer func() { _ = os.Remove(tempName) }()
	if err := temp.Chmod(0o600); err != nil {
		_ = temp.Close()
		return err
	}
	if _, err := temp.Write(content); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempName, target)
}

// zeroEntriesMessage 生成零条目的错误消息：若有权限跳过则点明原因与「怎么办」。
func (b *archiveBuilder) zeroEntriesMessage() string {
	if b.permissionSkips > 0 {
		// 人话 + 为什么（被权限拦截）+ 怎么办；不拼具体路径，避免泄露目录布局。
		return fmt.Sprintf("没有可备份的条目：%d 个源文件因权限不足被跳过（permission denied）；请检查属主与权限，或以 root 运行后重试", b.permissionSkips)
	}
	return "没有可备份的条目（路径为空或被 exclude 全部排除）"
}

// errnoText 提取底层 errno 文案，剥掉 fs.PathError 自带的宿主绝对路径，
// 避免把宿主机目录布局泄露给调用方；非 PathError 直接返回其文本。
func errnoText(err error) string {
	if err == nil {
		return ""
	}
	var pe *fs.PathError
	if errors.As(err, &pe) && pe.Err != nil {
		return pe.Err.Error()
	}
	return err.Error()
}
