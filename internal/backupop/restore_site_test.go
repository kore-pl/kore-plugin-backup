package backupop

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pengtang1024/kore/pkg/pluginapi"
)

// fakeKernelChannel 起一个假的内核受控通道（UDS）：校验 bearer 与路径，
// 按预设返回 site 侧校验结果。用于证明「本插件确实经由受控通道请求配置重建」，
// 而不是自己写 nginx 配置。
type fakeKernelChannel struct {
	socket  string
	status  int
	stdout  string
	stderr  string
	exit    int
	gotPath string
	gotAuth string
	gotBody string
	// actions 记录本次恢复实际请求过的 action_id 序列（应依次是 nginx-test / nginx-reload）。
	actions []string
}

// startFakeKernelChannel 在临时目录起通道并返回句柄；测试结束自动关闭。
func startFakeKernelChannel(t *testing.T, workspace string) *fakeKernelChannel {
	t.Helper()
	socket := filepath.Join(workspace, "kernel.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("监听 UDS: %v", err)
	}
	fake := &fakeKernelChannel{socket: socket, status: http.StatusOK, exit: 0}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.gotPath = r.URL.Path
		fake.gotAuth = r.Header.Get("Authorization")
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		fake.gotBody = string(buf[:n])
		var body struct {
			ActionID string `json:"action_id"`
		}
		_ = json.Unmarshal(buf[:n], &body)
		fake.actions = append(fake.actions, body.ActionID)
		if fake.status != http.StatusOK {
			w.WriteHeader(fake.status)
			_, _ = w.Write([]byte(`{"code":"E_NOTFOUND","message":"未知动作"}`))
			return
		}
		payload, _ := json.Marshal(siteChannelOutput{
			Stdout: fake.stdout, Stderr: fake.stderr, ExitCode: fake.exit,
		})
		_, _ = w.Write(payload)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = listener.Close()
	})
	return fake
}

// setChannelEnv 注入通道三要素（测试期间有效）。
func (f *fakeKernelChannel) setChannelEnv(t *testing.T) {
	t.Helper()
	t.Setenv("KORE_KERNEL_SOCK", f.socket)
	t.Setenv("KORE_PLUGIN_ID", "backup")
	t.Setenv("KORE_PLUGIN_TOKEN", "test-token")
}

// createSiteBackup 造一份「按站点实体」的备份，返回 id 与站点根。
func createSiteBackup(t *testing.T, workspace, domain string, files map[string]string) (string, string, Options) {
	t.Helper()
	root := filepath.Join(workspace, "sites", domain)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("建站点目录: %v", err)
	}
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("建子目录: %v", err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("写文件 %s: %v", name, err)
		}
	}
	stateDir := writeSiteManifest(t, map[string]string{domain: root})
	opts := Options{Dir: filepath.Join(workspace, "backups"), AllowRoots: []string{workspace}, StateDir: stateDir}
	raw, perr := Call("backup.create", json.RawMessage(
		`{"name":"site","targets":[{"kind":"site","id":"`+domain+`"}]}`), opts, nil)
	if perr != nil {
		t.Fatalf("按站点实体备份失败: %v", perr)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("解析 create: %v", err)
	}
	return created.ID, root, opts
}

// TestRestorePlanIdentifiesSite 校验 plan 能识别站点实体与其归档前缀。
func TestRestorePlanIdentifiesSite(t *testing.T) {
	workspace := t.TempDir()
	id, root, opts := createSiteBackup(t, workspace, "a.test", map[string]string{
		"index.html":     "<h1>kore</h1>",
		"assets/app.css": "body{}",
	})
	raw, perr := Call("backup.restore", json.RawMessage(`{"id":"`+id+`","plan_only":true}`), opts, nil)
	if perr != nil {
		t.Fatalf("plan: %v", perr)
	}
	var plan RestorePlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if len(plan.Sites) != 1 {
		t.Fatalf("应识别 1 个站点: %+v", plan.Sites)
	}
	site := plan.Sites[0]
	if site.Domain != "a.test" || site.Root != root {
		t.Fatalf("站点识别不对: %+v", site)
	}
	if site.ArchivePath != "a.test" {
		t.Fatalf("归档前缀应为顶层目录名 a.test，实际 %q（top_level=%v）", site.ArchivePath, plan.TopLevel)
	}
}

// TestRestoreSiteRequiresConfirmAndOverwrite 校验站点恢复的两级确认。
func TestRestoreSiteRequiresConfirmAndOverwrite(t *testing.T) {
	workspace := t.TempDir()
	id, root, opts := createSiteBackup(t, workspace, "a.test", map[string]string{"index.html": "v1"})

	_, perr := Call("backup.restore", json.RawMessage(`{"id":"`+id+`","sites":["a.test"]}`), opts, nil)
	if perr == nil || perr.Code != pluginapi.E_CONFLICT {
		t.Fatalf("缺 confirm 应 E_CONFLICT，得到 %q（%s）", perr.Code, perr.Message)
	}
	// 站点目录已存在 → 需要覆盖确认。
	_, perr = Call("backup.restore", json.RawMessage(
		`{"id":"`+id+`","sites":["a.test"],"confirm":"RESTORE `+id+`"}`), opts, nil)
	if perr == nil || perr.Code != "E_CONFLICT" {
		t.Fatalf("未确认覆盖应 E_CONFLICT，得到 %v", perr)
	}
	if !strings.Contains(perr.Message, "站点 a.test") {
		t.Fatalf("应说明将覆盖哪个站点: %q", perr.Message)
	}
	// 兜底：被拒绝的请求不得写入任何文件。
	content, err := os.ReadFile(filepath.Join(root, "index.html"))
	if err != nil || string(content) != "v1" {
		t.Fatalf("被拒绝的请求改动了站点文件: %q err=%v", content, err)
	}
}

// TestRestoreSiteFilesAndChannel 校验完整链路：文件恢复 + 受控通道 + 状态回读。
func TestRestoreSiteFilesAndChannel(t *testing.T) {
	workspace := t.TempDir()
	id, root, opts := createSiteBackup(t, workspace, "a.test", map[string]string{
		"index.html":     "<h1>kore</h1>",
		"assets/app.css": "body{}",
	})
	// 模拟「站点被删空」：恢复前目录里没有文件。
	if err := os.RemoveAll(root); err != nil {
		t.Fatalf("清空站点目录: %v", err)
	}
	channel := startFakeKernelChannel(t, workspace)
	channel.setChannelEnv(t)

	raw, perr := Call("backup.restore", json.RawMessage(
		`{"id":"`+id+`","sites":["a.test"],"confirm":"RESTORE `+id+`"}`), opts, nil)
	if perr != nil {
		t.Fatalf("站点恢复失败: %v", perr)
	}
	var data RestoreData
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("解析: %v", err)
	}
	if len(data.Sites) != 1 {
		t.Fatalf("应返回 1 个站点结果: %+v", data.Sites)
	}
	result := data.Sites[0]
	if result.FilesRestored == 0 {
		t.Fatalf("应解出文件: %+v", result)
	}
	// 文件真的回到站点目录。
	content, err := os.ReadFile(filepath.Join(root, "index.html"))
	if err != nil || string(content) != "<h1>kore</h1>" {
		t.Fatalf("站点文件未恢复: %q err=%v", content, err)
	}
	if _, err := os.Stat(filepath.Join(root, "assets", "app.css")); err != nil {
		t.Fatalf("子目录文件未恢复: %v", err)
	}
	// 配置重建确实经由内核受控通道（路径 + bearer + 域名载荷）。
	if !result.ConfigSynced {
		t.Fatalf("配置应经通道校验成功: %+v", result)
	}
	if channel.gotPath != siteRootActionPath {
		t.Fatalf("通道路径=%q，期望 %q", channel.gotPath, siteRootActionPath)
	}
	if channel.gotAuth != "Bearer test-token" {
		t.Fatalf("通道 bearer 不对: %q", channel.gotAuth)
	}
	// 通道请求的必须是 site 真实声明的两个 root 动作（先校验、再重载）；
	// 请求体只有 action_id，不携带任何可注入参数。
	if len(channel.actions) != 2 ||
		channel.actions[0] != siteConfigTestAction || channel.actions[1] != siteConfigReloadAction {
		t.Fatalf("通道动作序列=%v，期望 [%s %s]", channel.actions, siteConfigTestAction, siteConfigReloadAction)
	}
	if strings.Contains(channel.gotBody, "args") {
		t.Fatalf("nginx-test/reload 不接收追加参数，请求体不应含 args: %q", channel.gotBody)
	}
	// HTTP 不可用（测试环境没有 nginx）时 OK 必须为 false，但 detail 要说清下一步。
	if result.OK {
		t.Fatalf("没有 nginx 时不得声称 HTTP 可用: %+v", result)
	}
	if !strings.Contains(result.Detail, "HTTP") {
		t.Fatalf("detail 应说明 HTTP 可用性结论: %q", result.Detail)
	}
}

// TestRestoreSiteChannelUnavailable 校验通道不可用时如实标「配置未重建」。
func TestRestoreSiteChannelUnavailable(t *testing.T) {
	workspace := t.TempDir()
	id, root, opts := createSiteBackup(t, workspace, "a.test", map[string]string{"index.html": "v1"})
	if err := os.RemoveAll(root); err != nil {
		t.Fatalf("清空站点目录: %v", err)
	}
	// 显式清空通道三要素（内核未装配通道的本地场景）。
	t.Setenv("KORE_KERNEL_SOCK", "")
	t.Setenv("KORE_PLUGIN_TOKEN", "")

	raw, perr := Call("backup.restore", json.RawMessage(
		`{"id":"`+id+`","sites":["a.test"],"confirm":"RESTORE `+id+`"}`), opts, nil)
	if perr != nil {
		t.Fatalf("请求本身不应协议失败: %v", perr)
	}
	var data RestoreData
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("解析: %v", err)
	}
	result := data.Sites[0]
	if result.ConfigSynced {
		t.Fatalf("通道不可用时不得声称配置已重建: %+v", result)
	}
	if result.OK {
		t.Fatal("配置未重建时不得判成功")
	}
	if !strings.Contains(result.Detail, "受控通道") {
		t.Fatalf("detail 应说明通道不可用: %q", result.Detail)
	}
	if !strings.Contains(result.Detail, "网站") {
		t.Fatalf("detail 应给出用户可执行的下一步: %q", result.Detail)
	}
	// 文件仍然真的恢复了（失败是「配置未重建」，不是「文件没恢复」）。
	if _, err := os.Stat(filepath.Join(root, "index.html")); err != nil {
		t.Fatalf("文件应已恢复: %v", err)
	}
}

// TestRestoreSiteChannelFailure 校验 site 侧校验失败时的可读错误。
func TestRestoreSiteChannelFailure(t *testing.T) {
	workspace := t.TempDir()
	id, root, opts := createSiteBackup(t, workspace, "a.test", map[string]string{"index.html": "v1"})
	if err := os.RemoveAll(root); err != nil {
		t.Fatalf("清空站点目录: %v", err)
	}
	channel := startFakeKernelChannel(t, workspace)
	channel.setChannelEnv(t)
	channel.exit = 1
	channel.stderr = "nginx: [emerg] invalid server_name"

	raw, perr := Call("backup.restore", json.RawMessage(
		`{"id":"`+id+`","sites":["a.test"],"confirm":"RESTORE `+id+`"}`), opts, nil)
	if perr != nil {
		t.Fatalf("请求本身不应协议失败: %v", perr)
	}
	var data RestoreData
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("解析: %v", err)
	}
	result := data.Sites[0]
	if result.ConfigSynced || result.OK {
		t.Fatalf("site 侧失败时不得判成功: %+v", result)
	}
	if !strings.Contains(result.Detail, "invalid server_name") {
		t.Fatalf("应转述 site 侧失败原因: %q", result.Detail)
	}
}

// TestRestoreSiteOutsideRoots 校验站点根不在白名单时拒绝写入。
func TestRestoreSiteOutsideRoots(t *testing.T) {
	workspace := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.test")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("建目录: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outside, "index.html"), []byte("x"), 0o644); err != nil {
		t.Fatalf("写文件: %v", err)
	}
	stateDir := writeSiteManifest(t, map[string]string{"outside.test": outside})
	dir := filepath.Join(workspace, "backups")
	// 先放宽白名单造出备份（模拟「备份时允许、恢复时收紧」）。
	wide := Options{Dir: dir, AllowRoots: []string{workspace, outside}, StateDir: stateDir}
	raw, perr := Call("backup.create", json.RawMessage(
		`{"name":"site","targets":[{"kind":"site","id":"outside.test"}]}`), wide, nil)
	if perr != nil {
		t.Fatalf("建备份失败: %v", perr)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("解析: %v", err)
	}
	// 收紧白名单后恢复：必须拒绝，且不得写文件。
	narrow := Options{Dir: dir, AllowRoots: []string{workspace}, StateDir: stateDir}
	// 站点目录已存在 → 必须同时确认覆盖，否则拒绝点在「未确认」而不是「越界」。
	restoreRaw, perr := Call("backup.restore", json.RawMessage(
		`{"id":"`+created.ID+`","sites":["outside.test"],"confirm":"RESTORE `+created.ID+
			`","acknowledge_overwrite":true}`), narrow, nil)
	if perr != nil {
		t.Fatalf("请求本身不应协议失败: %v", perr)
	}
	var data RestoreData
	if err := json.Unmarshal(restoreRaw, &data); err != nil {
		t.Fatalf("解析 restore: %v", err)
	}
	if len(data.Sites) != 1 || data.Sites[0].OK {
		t.Fatalf("白名单外站点必须判失败: %+v", data.Sites)
	}
	if !strings.Contains(data.Sites[0].Detail, "允许的根路径") {
		t.Fatalf("应给出加入白名单的下一步: %q", data.Sites[0].Detail)
	}
}

// TestRestoreSiteUnknownDomain 校验请求备份里没有的站点时明确拒绝。
func TestRestoreSiteUnknownDomain(t *testing.T) {
	workspace := t.TempDir()
	id, _, opts := createSiteBackup(t, workspace, "a.test", map[string]string{"index.html": "v1"})
	_, perr := Call("backup.restore", json.RawMessage(
		`{"id":"`+id+`","sites":["b.test"],"confirm":"RESTORE `+id+`"}`), opts, nil)
	if perr == nil || perr.Code != "E_NOTFOUND" {
		t.Fatalf("未知站点应 E_NOTFOUND，得到 %v", perr)
	}
}

// TestRestoreFileOnlyBackupRejectsSiteDimension 校验文件备份不能按站点维度恢复。
func TestRestoreFileOnlyBackupRejectsSiteDimension(t *testing.T) {
	workspace := t.TempDir()
	source := filepath.Join(workspace, "src")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatalf("建源目录: %v", err)
	}
	if err := os.WriteFile(filepath.Join(source, "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("写文件: %v", err)
	}
	opts := Options{Dir: filepath.Join(workspace, "backups"), AllowRoots: []string{workspace}}
	raw, perr := Call("backup.create", json.RawMessage(`{"name":"files","paths":[`+jsonQuote(source)+`]}`), opts, nil)
	if perr != nil {
		t.Fatalf("create: %v", perr)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatalf("解析: %v", err)
	}
	_, perr = Call("backup.restore", json.RawMessage(
		`{"id":"`+created.ID+`","sites":["a.test"],"confirm":"RESTORE `+created.ID+`"}`), opts, nil)
	if perr == nil || perr.Code != "E_CONFLICT" {
		t.Fatalf("文件备份按站点维度恢复应 E_CONFLICT，得到 %v", perr)
	}
	if !strings.Contains(perr.Message, "files") {
		t.Fatalf("应指出改用 files 维度: %q", perr.Message)
	}
}
