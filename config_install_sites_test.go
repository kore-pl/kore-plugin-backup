package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/pengtang1024/kore-plugin-backup/internal/backupop"
	"github.com/pengtang1024/kore-plugin-backup/internal/plugincfg"
	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// writeInstallSiteManifest 造一份 site 插件清单与 vhost，模拟内核把站点根落到 <install>/sites/<domain>。
func writeInstallSiteManifest(t *testing.T, stateDir, domain, root string) {
	t.Helper()
	siteDir := filepath.Join(stateDir, "plugins", "site")
	if err := os.MkdirAll(siteDir, 0o700); err != nil {
		t.Fatalf("建 site 状态目录: %v", err)
	}
	vhost := filepath.Join(siteDir, "kore-site-"+domain+".conf")
	content := "server {\n    listen 80;\n    server_name " + domain + ";\n    root " + root + ";\n}\n"
	if err := os.WriteFile(vhost, []byte(content), 0o600); err != nil {
		t.Fatalf("写 vhost: %v", err)
	}
	manifest := map[string]any{
		"version": 1,
		"sites":   map[string]string{domain: vhost},
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("编码清单: %v", err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "kore-site-manifest.json"), data, 0o600); err != nil {
		t.Fatalf("写清单: %v", err)
	}
}

// TestDefaultAllowRootsNoInstall 未注入 KORE_INSTALL_DIR 时白名单逐字保持基础两项，/var/www 仍可用。
func TestDefaultAllowRootsNoInstall(t *testing.T) {
	t.Setenv("KORE_INSTALL_DIR", "")
	got := defaultAllowRoots()
	want := []string{"/var/www", "/etc/kore"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("未注入安装根时默认白名单=%v，期望 %v", got, want)
	}
	t.Logf("ACCEPT 未注入时默认白名单=%v（/var/www 仍可用）", got)
}

// TestDefaultAllowRootsWithInstall 注入安装根时只追加 <install>/sites，绝不把整个 <install> 纳入。
func TestDefaultAllowRootsWithInstall(t *testing.T) {
	install := "/opt/kore-r4"
	t.Setenv("KORE_INSTALL_DIR", install)
	got := defaultAllowRoots()
	want := []string{"/var/www", "/etc/kore", filepath.Join(install, "sites")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("注入安装根后默认白名单=%v，期望 %v", got, want)
	}
	for _, root := range got {
		if root == install {
			t.Fatal("整个安装根被纳入白名单：config/ 口令哈希与 data/state.db 有外泄风险")
		}
	}
	// 尾斜杠注入必须 Clean 归一，不能多出一条重复根。
	t.Setenv("KORE_INSTALL_DIR", install+"/")
	if got = defaultAllowRoots(); !reflect.DeepEqual(got, want) {
		t.Fatalf("尾斜杠注入后默认白名单=%v，期望 %v", got, want)
	}
	t.Logf("ACCEPT 注入后默认白名单=%v（只加 sites 子目录，尾斜杠 Clean 归一）", got)
}

// TestInstallSitesBackupPlan 正例：注入安装根后，从 vhost 解析出的 <install>/sites/<domain>
// 在默认白名单内，backup.targets 标可用且 backup.create 能按实体建成备份计划。
func TestInstallSitesBackupPlan(t *testing.T) {
	install := t.TempDir()
	t.Setenv("KORE_INSTALL_DIR", install)
	t.Setenv("KORE_BACKUP_ALLOW_ROOTS", "")
	t.Setenv("KORE_BACKUP_DIR", "")
	siteRoot := filepath.Join(install, "sites", "a.test")
	if err := os.MkdirAll(siteRoot, 0o755); err != nil {
		t.Fatalf("建安装内站点根: %v", err)
	}
	if err := os.WriteFile(filepath.Join(siteRoot, "index.html"), []byte("<h1>kore</h1>"), 0o644); err != nil {
		t.Fatalf("写站点文件: %v", err)
	}
	stateDir := t.TempDir()
	writeInstallSiteManifest(t, stateDir, "a.test", siteRoot)

	values, _, err := resolveBackupValues(plugincfg.NewStore(t.TempDir()))
	if err != nil {
		t.Fatalf("解析默认配置: %v", err)
	}
	if !r4Contains(values.AllowRoots, filepath.Join(install, "sites")) {
		t.Fatalf("默认白名单未含 <install>/sites: %v", values.AllowRoots)
	}
	opts := backupop.Options{Dir: filepath.Join(t.TempDir(), "backups"), AllowRoots: values.AllowRoots, StateDir: stateDir}

	raw, perr := backupop.Call("backup.targets", json.RawMessage(`{}`), opts, nil)
	if perr != nil {
		t.Fatalf("targets 失败: %v", perr)
	}
	var list backupop.EntityList
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatalf("解析 targets: %v", err)
	}
	var found *backupop.BackupEntity
	for i := range list.Entities {
		if list.Entities[i].Kind == backupop.EntityKindSite && list.Entities[i].ID == "a.test" {
			found = &list.Entities[i]
		}
	}
	if found == nil || !found.Available || found.SiteRoot != siteRoot {
		t.Fatalf("安装内站点应可用: %+v", found)
	}
	t.Logf("ACCEPT 安装内站点实体可用: domain=a.test site_root=%s", found.SiteRoot)

	created, perr := backupop.Call("backup.create", json.RawMessage(
		`{"name":"install-site","targets":[{"kind":"site","id":"a.test"}]}`), opts, nil)
	if perr != nil {
		t.Fatalf("按安装内站点实体建备份失败: %v", perr)
	}
	var result struct {
		Entries int `json:"entries"`
	}
	if err := json.Unmarshal(created, &result); err != nil {
		t.Fatalf("解析 create: %v", err)
	}
	if result.Entries == 0 {
		t.Fatal("安装内站点备份应写入条目，实际为空")
	}
	t.Logf("ACCEPT 安装内站点备份计划建成: entries=%d", result.Entries)
}

// TestInstallNonSitesRejected 反例：安装根本身与 config/data 子目录仍在白名单外，state.db 不得被备份。
func TestInstallNonSitesRejected(t *testing.T) {
	install := t.TempDir()
	t.Setenv("KORE_INSTALL_DIR", install)
	roots := defaultAllowRoots()
	for _, dir := range []string{
		filepath.Join(install, "sites", "a.test"),
		filepath.Join(install, "sites-evil", "a.test"),
		filepath.Join(install, "config"),
		filepath.Join(install, "data"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("建目录 %s: %v", dir, err)
		}
	}
	stateDB := filepath.Join(install, "data", "state.db")
	if err := os.WriteFile(stateDB, []byte("secret"), 0o600); err != nil {
		t.Fatalf("写 state.db: %v", err)
	}

	if _, perr := backupop.ResolveBackupPath(filepath.Join(install, "sites", "a.test"), roots); perr != nil {
		t.Fatalf("<install>/sites/<domain> 应在白名单内: %v", perr)
	}
	t.Logf("ACCEPT <install>/sites/a.test 在默认白名单内")
	for _, path := range []string{install,
		filepath.Join(install, "sites-evil", "a.test"),
		filepath.Join(install, "config"),
		filepath.Join(install, "data"),
		stateDB,
	} {
		_, perr := backupop.ResolveBackupPath(path, roots)
		if perr == nil || perr.Code != pluginapi.E_INVALID {
			t.Fatalf("%s 应被白名单拒绝，得到 %v", path, perr)
		}
		t.Logf("REJECT %s: %s", path, perr.Message)
	}

	// 方法级反例：显式把 state.db 作为备份源也必须 E_INVALID，不能静默打进备份包。
	opts := backupop.Options{Dir: filepath.Join(t.TempDir(), "backups"), AllowRoots: roots}
	params, _ := json.Marshal(map[string]any{"name": "leak", "paths": []string{stateDB}})
	_, perr := backupop.Call("backup.create", params, opts, nil)
	if perr == nil || perr.Code != pluginapi.E_INVALID {
		t.Fatalf("备份 state.db 应 E_INVALID，得到 %v", perr)
	}
	t.Logf("REJECT backup.create(paths=[<install>/data/state.db]): %s", perr.Message)
}

// TestConfigSchemaShowsInstallSites 校验 config.get 表单的默认值与文案同步到安装内 sites。
func TestConfigSchemaShowsInstallSites(t *testing.T) {
	install := "/opt/kore-r4"
	t.Setenv("KORE_INSTALL_DIR", install)
	schema := backupSchema("/tmp/kore-backups")
	for _, field := range schema.Fields {
		if field.Key != "allow_roots" {
			continue
		}
		var defaults []string
		if err := json.Unmarshal(field.Default, &defaults); err != nil {
			t.Fatalf("解析默认值: %v", err)
		}
		if !r4Contains(defaults, filepath.Join(install, "sites")) {
			t.Fatalf("表单默认值未含 <install>/sites: %v", defaults)
		}
		if !strings.Contains(field.Help, "<install>/sites") || !strings.Contains(field.Placeholder, "<install>/sites") {
			t.Fatalf("文案未同步安装内 sites: help=%q placeholder=%q", field.Help, field.Placeholder)
		}
		t.Logf("ACCEPT 表单默认值=%v，Help/Placeholder 已同步 <install>/sites", defaults)
		return
	}
	t.Fatal("表单缺少 allow_roots 字段")
}

// r4Contains 报告切片是否含目标字符串。
func r4Contains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}
