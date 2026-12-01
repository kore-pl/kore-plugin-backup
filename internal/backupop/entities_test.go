package backupop

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// writeSiteManifest 造一份 site 插件清单（<state>/plugins/site/kore-site-manifest.json）
// 与对应的 vhost 文件，返回 stateDir。
func writeSiteManifest(t *testing.T, sites map[string]string) string {
	t.Helper()
	stateDir := t.TempDir()
	siteDir := filepath.Join(stateDir, "plugins", "site")
	if err := os.MkdirAll(siteDir, 0o700); err != nil {
		t.Fatalf("建 site 状态目录: %v", err)
	}
	manifest := siteManifestFile{Version: 1, Sites: map[string]string{}}
	for domain, root := range sites {
		vhost := filepath.Join(siteDir, "kore-site-"+domain+".conf")
		content := "# kore-plugin-site managed vhost for " + domain + "\n" +
			"server {\n    listen 80;\n    server_name " + domain + ";\n    root " + root + ";\n}\n"
		if err := os.WriteFile(vhost, []byte(content), 0o600); err != nil {
			t.Fatalf("写 vhost: %v", err)
		}
		manifest.Sites[domain] = vhost
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("编码清单: %v", err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, siteManifestName), data, 0o600); err != nil {
		t.Fatalf("写清单: %v", err)
	}
	return stateDir
}

// TestTargetsSiteEntities 校验站点实体：域名 + 根目录 + 白名单判定。
func TestTargetsSiteEntities(t *testing.T) {
	workspace := t.TempDir()
	inside := filepath.Join(workspace, "sites", "a.test")
	outside := filepath.Join(t.TempDir(), "b.test")
	for _, dir := range []string{inside, outside} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("建站点目录: %v", err)
		}
	}
	stateDir := writeSiteManifest(t, map[string]string{"a.test": inside, "b.test": outside})
	opts := Options{Dir: filepath.Join(workspace, "backups"), AllowRoots: []string{workspace}, StateDir: stateDir}

	raw, perr := Call("backup.targets", json.RawMessage(`{}`), opts, nil)
	if perr != nil {
		t.Fatalf("targets 失败: %v", perr)
	}
	var list EntityList
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if list.Sites != 2 {
		t.Fatalf("应识别 2 个站点，实际 %d（%+v）", list.Sites, list.Entities)
	}
	byID := map[string]BackupEntity{}
	for _, entity := range list.Entities {
		byID[entity.Kind+"\x00"+entity.ID] = entity
	}
	good, ok := byID["site\x00a.test"]
	if !ok || !good.Available || good.SiteRoot != inside {
		t.Fatalf("白名单内站点应可用: %+v", good)
	}
	blocked, ok := byID["site\x00b.test"]
	if !ok {
		t.Fatal("白名单外站点也应如实列出")
	}
	if blocked.Available {
		t.Fatalf("白名单外站点不应可用: %+v", blocked)
	}
	if !strings.Contains(blocked.Reason, "允许的根路径") {
		t.Fatalf("应给出加入白名单的下一步: %q", blocked.Reason)
	}
}

// TestTargetsDatabaseEntities 校验数据库实体来自 db 插件配置（只读）。
func TestTargetsDatabaseEntities(t *testing.T) {
	workspace := t.TempDir()
	stub := newStubDB(t, filepath.Join(workspace, "stub"), "mysql")
	stub.writeFile("databases.txt", "shop\nblog\ninformation_schema\n")
	stateDir := filepath.Join(workspace, "state")
	dbDir := filepath.Join(stateDir, "plugins", "db-mysql")
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		t.Fatalf("建 db 状态目录: %v", err)
	}
	cfg := dbMysqlConfigFile{Host: "127.0.0.1", Port: 3306, User: "kore", Password: "s3cr3t"}
	data, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(dbDir, "config.json"), data, 0o600); err != nil {
		t.Fatalf("写 db 配置: %v", err)
	}
	// 连接信息来自 db 插件配置；客户端路径用本插件自己的（DumpBin 同目录的 mysql 替身）。
	opts := Options{
		Dir: filepath.Join(workspace, "backups"), AllowRoots: []string{workspace}, StateDir: stateDir,
		DB: MySQLConfig{Host: "127.0.0.1", Port: 3306, User: "kore", Password: "s3cr3t",
			DumpBin: filepath.Join(stub.dir, "mysqldump")},
	}

	raw, perr := Call("backup.targets", json.RawMessage(`{}`), opts, nil)
	if perr != nil {
		t.Fatalf("targets 失败: %v", perr)
	}
	var list EntityList
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if list.Databases != 2 {
		t.Fatalf("应识别 2 个业务库（系统库排除），实际 %d（%+v）", list.Databases, list.Entities)
	}
	for _, entity := range list.Entities {
		if entity.Kind != EntityKindDatabase {
			continue
		}
		if entity.ID != "shop" && entity.ID != "blog" {
			t.Fatalf("意外库实体: %+v", entity)
		}
		if !entity.Available || entity.Engine != EngineMySQL {
			t.Fatalf("库实体应可用且标引擎: %+v", entity)
		}
	}
	if list.DatabaseSource.Status != EntitySourceOK {
		t.Fatalf("数据库来源应 ok: %+v", list.DatabaseSource)
	}
	// 密码绝不能出现在结果里。
	if strings.Contains(string(raw), "s3cr3t") {
		t.Fatal("实体清单泄露了数据库密码")
	}
}

// TestTargetsMissingSourcesAreHonest 校验两个来源都读不到时如实标注（不编造实体）。
func TestTargetsMissingSourcesAreHonest(t *testing.T) {
	workspace := t.TempDir()
	opts := Options{
		Dir: filepath.Join(workspace, "backups"), AllowRoots: []string{workspace},
		StateDir: filepath.Join(workspace, "empty-state"),
	}
	raw, perr := Call("backup.targets", json.RawMessage(`{}`), opts, nil)
	if perr != nil {
		t.Fatalf("targets 失败: %v", perr)
	}
	var list EntityList
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if len(list.Entities) != 0 {
		t.Fatalf("没有来源时不得编造实体: %+v", list.Entities)
	}
	if list.SiteSource.Status != EntitySourceMissing {
		t.Fatalf("站点来源应 missing: %+v", list.SiteSource)
	}
	if list.DatabaseSource.Status != EntitySourceMissing {
		t.Fatalf("数据库来源应 missing: %+v", list.DatabaseSource)
	}
	if list.Hint == "" {
		t.Fatal("空清单必须给下一步")
	}
}

// TestTargetsNoStateDir 校验没有 KORE_STATE_DIR 时也不 panic、如实说明。
func TestTargetsNoStateDir(t *testing.T) {
	workspace := t.TempDir()
	opts := Options{Dir: filepath.Join(workspace, "backups"), AllowRoots: []string{workspace}}
	raw, perr := Call("backup.targets", json.RawMessage(`{}`), opts, nil)
	if perr != nil {
		t.Fatalf("targets 失败: %v", perr)
	}
	var list EntityList
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if list.SiteSource.Status != EntitySourceMissing ||
		!strings.Contains(list.SiteSource.Reason, "状态目录") {
		t.Fatalf("应说明缺状态目录: %+v", list.SiteSource)
	}
}

// TestCreateWithSiteEntity 校验按站点实体勾选备份：路径来自实体清单，元数据记录实体。
func TestCreateWithSiteEntity(t *testing.T) {
	workspace := t.TempDir()
	root := filepath.Join(workspace, "sites", "a.test")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("建站点目录: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "index.html"), []byte("<h1>kore</h1>"), 0o644); err != nil {
		t.Fatalf("写站点文件: %v", err)
	}
	stateDir := writeSiteManifest(t, map[string]string{"a.test": root})
	opts := Options{Dir: filepath.Join(workspace, "backups"), AllowRoots: []string{workspace}, StateDir: stateDir}

	raw, perr := Call("backup.create", json.RawMessage(
		`{"name":"site-entity","targets":[{"kind":"site","id":"a.test"}]}`), opts, nil)
	if perr != nil {
		t.Fatalf("按实体创建失败: %v", perr)
	}
	var created struct {
		ID         string   `json:"id"`
		Dimensions []string `json:"dimensions"`
		Entries    int      `json:"entries"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if created.Entries == 0 {
		t.Fatal("按实体备份应真的写入条目")
	}
	if !hasString(created.Dimensions, DimensionSite) {
		t.Fatalf("勾选站点应隐含 site 维度: %+v", created.Dimensions)
	}
	// 元数据必须记录实体（恢复侧据此重建站点）。
	meta, ok := readArchiveMeta(opts.Dir, created.ID)
	if !ok {
		t.Fatal("备份缺少元数据")
	}
	if len(meta.Entities) != 1 {
		t.Fatalf("元数据实体数=%d，期望 1（%+v）", len(meta.Entities), meta.Entities)
	}
	if meta.Entities[0].Kind != EntityKindSite || meta.Entities[0].ID != "a.test" ||
		meta.Entities[0].Path != root {
		t.Fatalf("实体记录不对: %+v", meta.Entities[0])
	}
}

// TestCreateWithUnknownEntity 校验勾选不存在的实体时拒绝（不静默改成别的范围）。
func TestCreateWithUnknownEntity(t *testing.T) {
	workspace := t.TempDir()
	stateDir := writeSiteManifest(t, map[string]string{})
	opts := Options{Dir: filepath.Join(workspace, "backups"), AllowRoots: []string{workspace}, StateDir: stateDir}
	_, perr := Call("backup.create", json.RawMessage(
		`{"name":"x","targets":[{"kind":"site","id":"nope.test"}]}`), opts, nil)
	if perr == nil || perr.Code != pluginapi.E_NOTFOUND {
		t.Fatalf("未知实体应 E_NOTFOUND，得到 %v", perr)
	}
	if !strings.Contains(perr.Message, "重新检测") {
		t.Fatalf("应给出刷新清单的下一步: %q", perr.Message)
	}
}

// TestCreateWithUnavailableEntity 校验勾选不可用实体时给 E_CONFLICT 与原因。
func TestCreateWithUnavailableEntity(t *testing.T) {
	workspace := t.TempDir()
	outside := filepath.Join(t.TempDir(), "b.test")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("建站点目录: %v", err)
	}
	stateDir := writeSiteManifest(t, map[string]string{"b.test": outside})
	opts := Options{Dir: filepath.Join(workspace, "backups"), AllowRoots: []string{workspace}, StateDir: stateDir}
	_, perr := Call("backup.create", json.RawMessage(
		`{"name":"x","targets":[{"kind":"site","id":"b.test"}]}`), opts, nil)
	if perr == nil || perr.Code != pluginapi.E_CONFLICT {
		t.Fatalf("不可用实体应 E_CONFLICT，得到 %v", perr)
	}
	if !strings.Contains(perr.Message, "允许的根路径") {
		t.Fatalf("应给出加入白名单的下一步: %q", perr.Message)
	}
}

// TestCreateEntityValidation 校验实体参数的形状校验。
func TestCreateEntityValidation(t *testing.T) {
	workspace := t.TempDir()
	stateDir := writeSiteManifest(t, map[string]string{})
	opts := Options{Dir: filepath.Join(workspace, "backups"), AllowRoots: []string{workspace}, StateDir: stateDir}
	cases := []struct{ name, params, want string }{
		{"未知 kind", `{"name":"x","targets":[{"kind":"volume","id":"v"}]}`, "site 与 database"},
		{"空 id", `{"name":"x","targets":[{"kind":"site","id":" "}]}`, "不能为空"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, perr := Call("backup.create", json.RawMessage(tc.params), opts, nil)
			if perr == nil || perr.Code != pluginapi.E_INVALID {
				t.Fatalf("期望 E_INVALID，得到 %v", perr)
			}
			if !strings.Contains(perr.Message, tc.want) {
				t.Fatalf("错误信息 %q 未含 %q", perr.Message, tc.want)
			}
		})
	}
}

// TestSourcesDetectIncludesEntities 校验 sources.detect 同时给出路径与实体清单。
func TestSourcesDetectIncludesEntities(t *testing.T) {
	workspace := t.TempDir()
	root := filepath.Join(workspace, "www", "a.test")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("建站点目录: %v", err)
	}
	stateDir := writeSiteManifest(t, map[string]string{"a.test": root})
	opts := Options{Dir: filepath.Join(workspace, "backups"), AllowRoots: []string{workspace}, StateDir: stateDir}
	raw, perr := Call("backup.sources.detect", json.RawMessage(`{}`), opts, nil)
	if perr != nil {
		t.Fatalf("detect 失败: %v", perr)
	}
	var result SourcesDetectResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if len(result.Entities) != 1 || result.Entities[0].ID != "a.test" {
		t.Fatalf("sources.detect 应带站点实体: %+v", result.Entities)
	}
	if result.EntitySources.Site.Status != EntitySourceOK {
		t.Fatalf("实体来源状态不对: %+v", result.EntitySources)
	}
	// 路径维度的既有契约不变：白名单回显与候选探测清单仍在（/var/www 等候选在本机
	// 存在与否不影响契约本身，因此断言的是「探测真的跑过」，不是宿主机有没有这些目录）。
	if len(result.AllowRoots) == 0 || len(result.Checked) == 0 {
		t.Fatalf("路径维度探测退化: allow_roots=%v checked=%v", result.AllowRoots, result.Checked)
	}
	if result.DetectedAt == "" {
		t.Fatal("detect 必须回填探测时间")
	}
}

// TestTargetsSourceFailureIsReadable 校验来源损坏时 Status=failed 且原因可读，
// 且**不**把损坏读成「没有实体」——那是两种完全不同的结论。
func TestTargetsSourceFailureIsReadable(t *testing.T) {
	workspace := t.TempDir()
	stateDir := filepath.Join(workspace, "state")
	siteDir := filepath.Join(stateDir, "plugins", "site")
	if err := os.MkdirAll(siteDir, 0o700); err != nil {
		t.Fatalf("建 site 状态目录: %v", err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, siteManifestName), []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("写坏清单: %v", err)
	}
	opts := Options{Dir: filepath.Join(workspace, "backups"), AllowRoots: []string{workspace}, StateDir: stateDir}
	raw, perr := Call("backup.targets", json.RawMessage(`{}`), opts, nil)
	if perr != nil {
		t.Fatalf("targets 不应因来源损坏而整体失败（另一来源仍可用）: %v", perr)
	}
	var list EntityList
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if list.SiteSource.Status != EntitySourceFailed {
		t.Fatalf("坏清单应标 failed，实际 %+v", list.SiteSource)
	}
	if !strings.Contains(list.SiteSource.Reason, "手填") {
		t.Fatalf("应给出「改用手填」的下一步: %q", list.SiteSource.Reason)
	}
}
