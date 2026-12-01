package backupop

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// 站点实体恢复：文件 + 配置 + 可用性回读。
//
// 边界（G-13 / ADR-0018）：本插件**不写 nginx 配置**——站点配置的唯一owner是 site 插件。
// 但协议禁止插件间直连（PLUGIN-PROTOCOL §2：插件 A 不得 dial 插件 B 的 socket），
// 因此本插件的做法是：
//  1. 自己解出并落盘站点目录（文件维度，副作用在本插件受控的 target 目录内）；
//  2. 通过**内核受控通道**（POST /api/v1/plugins/site/root-action，与 root-action
//     同一条三重校验通道）请求 site 侧重建/校验配置；通道不可用时如实标注
//     config_synced=false 并给出用户可执行的下一步，不假装成功；
//  3. 回读站点状态（HTTP 探测本机站点地址）验证可用性。
//
// 通道请求带插件 bearer（KORE_PLUGIN_TOKEN 内核注入），与 site / firewall 等插件
// 使用同一条 client 形态；本插件不新增内核端点、不扩权。
const (
	// siteRootActionHost 是内核受控通道的固定 Host（UDS 上的虚拟主机名）。
	siteRootActionHost = "kore"
	// siteRootActionPath 是受控通道路径前缀（与内核 handlers.go 的路由同形）。
	siteRootActionPath = "/api/v1/plugins/site/root-action"
	// siteChannelTimeout 是通道请求超时。
	siteChannelTimeout = 20 * time.Second
	// siteConfigTestAction / siteConfigReloadAction 是 site 插件真实声明的两个
	// root 动作（读 kore-plugin-site/info.json 的 root_actions，不猜）：
	//   nginx-test   校验 nginx 配置语法（nginx -t）
	//   nginx-reload 热重载 nginx（nginx -s reload）
	// 站点文件就位后，配置是否生效取决于这两步：校验现有 vhost、让 nginx 重新加载。
	// 本插件不写 vhost（那是 site 的 vhost-write 受控写动作），只触发校验+重载。
	siteConfigTestAction   = "nginx-test"
	siteConfigReloadAction = "nginx-reload"
	// siteProbeTimeout 是站点 HTTP 可用性探测超时。
	siteProbeTimeout = 5 * time.Second
)

// siteChannelOutput 是内核受控通道的响应形状（只取展示需要的字段）。
type siteChannelOutput struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
}

// restoreSites 逐站点恢复：解文件 → 请求 site 重建配置 → 回读状态与 HTTP。
func restoreSites(spec RestoreSpec, data *RestoreData) {
	staging, err := extractSiteStaging(spec)
	if err != nil {
		for _, site := range spec.Sites {
			data.Sites = append(data.Sites, SiteRestoreResult{
				Domain: site.Domain, Root: site.Root, OK: false,
				Error:  err.Error(),
				Detail: "未执行：解出备份内的站点目录失败。",
			})
		}
		return
	}
	defer func() { _ = os.RemoveAll(staging) }()
	for index, site := range spec.Sites {
		data.Sites = append(data.Sites, restoreOneSite(spec, site, staging))
		if spec.Progress != nil {
			spec.Progress(restoreStageSite, index+1)
		}
	}
	failed := 0
	for _, item := range data.Sites {
		if !item.OK {
			failed++
		}
	}
	data.Steps = append(data.Steps, RestoreStep{
		Name: restoreStageSite, Label: "站点恢复",
		OK:     failed == 0,
		Detail: fmt.Sprintf("站点 %d 个，成功 %d 个，失败 %d 个", len(data.Sites), len(data.Sites)-failed, failed),
	})
}

// restoreOneSite 恢复单个站点：文件 → 配置 → 可用性。
func restoreOneSite(spec RestoreSpec, site RestoreSite, staging string) SiteRestoreResult {
	result := SiteRestoreResult{Domain: site.Domain, Root: site.Root}
	if strings.TrimSpace(site.Root) == "" {
		result.Error = "备份没有记录该站点的根目录"
		result.Detail = "无法恢复：缺根目录就无法确定往哪写文件。"
		return result
	}
	if !underAnyRoot(site.Root, spec.AllowRoots) {
		result.Error = "站点目录不在允许的根路径内"
		result.Detail = "未写入任何文件。怎么办：到「备份设置 → 允许的根路径」加入 " +
			filepath.Dir(site.Root) + " 后重试。"
		return result
	}
	source := filepath.Join(staging, filepath.FromSlash(site.ArchivePath))
	if site.ArchivePath == "" {
		result.Error = "备份内找不到该站点的目录（归档里没有 " + filepath.Base(site.Root) + "/）"
		result.Detail = "未写入任何文件。怎么办：用 files 维度恢复到目标目录后手工处理。"
		return result
	}
	files, err := copyTree(source, site.Root)
	if err != nil {
		result.Error = err.Error()
		result.Detail = "拷贝站点文件失败，站点未完成恢复。"
		return result
	}
	result.FilesRestored = files
	// 配置：请求 site 受控通道校验并重载（本插件不写 nginx 配置）。
	synced, syncDetail := requestSiteConfigSync(site.Domain)
	result.ConfigSynced = synced
	// 可用性：回读一次 HTTP（只探本机回环，不出网）。
	status, probeErr := probeSiteHTTP(site.Domain)
	result.HTTPStatus = status
	result.Enabled = synced
	result.OK = synced && status > 0 && status < 500
	switch {
	case result.OK:
		result.Detail = fmt.Sprintf("文件 %d 个条目已就位；站点配置已由 site 通道校验；HTTP %d 可用", files, status)
	case !synced:
		result.Detail = "文件已就位（" + fmt.Sprint(files) + " 个条目），但站点配置未重建：" + syncDetail
	default:
		probeText := "未探测到响应"
		if probeErr != "" {
			probeText = probeErr
		}
		result.Detail = fmt.Sprintf("文件已就位、配置已校验，但 HTTP 不可用（%s）；怎么办：确认 nginx 在跑、站点根权限可读后重试。", probeText)
	}
	return result
}

// copyTree 把 source 目录内容拷到 target（含子目录、文件模式；符号链接按链接重建）。
//
// target 不存在则创建；存在则**合并覆盖**（站点恢复的语义是「回到备份时的状态」，
// 但不清空用户后来加的其它文件——清空属于删除动作，不在恢复默认范围内）。
func copyTree(source, target string) (int, error) {
	if !dirExists(source) {
		return 0, newOpError(ErrNotFound, "备份内的站点目录不存在: "+filepath.Base(source))
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return 0, newOpError(ErrInternal, "创建站点目录失败: "+err.Error())
	}
	count := 0
	err := filepath.WalkDir(source, func(current string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, relErr := filepath.Rel(source, current)
		if relErr != nil {
			return relErr
		}
		if rel == "." {
			return nil
		}
		dest := filepath.Join(target, rel)
		if !withinPath(target, dest) {
			return newOpError(ErrInvalid, "站点文件路径越出站点目录")
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return infoErr
		}
		switch {
		case entry.IsDir():
			if err := os.MkdirAll(dest, info.Mode().Perm()|0o700); err != nil {
				return err
			}
			count++
			return nil
		case info.Mode()&os.ModeSymlink != 0:
			linkTarget, readErr := os.Readlink(current)
			if readErr != nil {
				return readErr
			}
			_ = os.Remove(dest)
			if err := os.Symlink(linkTarget, dest); err != nil {
				return err
			}
			count++
			return nil
		case info.Mode().IsRegular():
			if err := copyFile(current, dest, info.Mode().Perm()); err != nil {
				return err
			}
			count++
			return nil
		default:
			return nil
		}
	})
	if err != nil {
		if opErr, ok := err.(*OpError); ok {
			return count, opErr
		}
		return count, newOpError(ErrInternal, "拷贝站点文件失败: "+err.Error())
	}
	return count, nil
}

// copyFile 复制单个文件并保留权限位（不保留 setuid/setgid）。
func copyFile(source, dest string, mode os.FileMode) error {
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	return os.WriteFile(dest, data, mode&0o777)
}

// extractSiteStaging 把备份包里的站点目录解到临时目录。
func extractSiteStaging(spec RestoreSpec) (string, error) {
	archivePath, compression, err := resolveArchive(spec.Dir, spec.ID)
	if err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(spec.Dir, ".kore-restore-site-*")
	if err != nil {
		return "", newOpError(ErrInternal, "创建站点恢复临时目录失败: "+err.Error())
	}
	filters := make([]string, 0, len(spec.Sites))
	for _, site := range spec.Sites {
		if site.ArchivePath != "" {
			filters = append(filters, site.ArchivePath)
		}
	}
	if len(filters) == 0 {
		_ = os.RemoveAll(staging)
		return "", newOpError(ErrNotFound, "备份里没有可恢复的站点目录")
	}
	restored, _, err := extractArchiveFrom(archivePath, compression, staging, filters)
	if err != nil {
		_ = os.RemoveAll(staging)
		return "", err
	}
	if restored == 0 {
		_ = os.RemoveAll(staging)
		return "", newOpError(ErrNotFound, "已识别的站点目录在备份里不存在")
	}
	return staging, nil
}

// requestSiteConfigSync 经内核受控通道请求 site 侧校验并重载站点配置。
//
// 通道三要素（KORE_KERNEL_SOCK / KORE_PLUGIN_ID / KORE_PLUGIN_TOKEN）任一缺失时
// 返回 (false, 原因)，由调用方如实标注「配置未重建」——不假装成功。
func requestSiteConfigSync(domain string) (bool, string) {
	socket := strings.TrimSpace(os.Getenv("KORE_KERNEL_SOCK"))
	id := strings.TrimSpace(os.Getenv("KORE_PLUGIN_ID"))
	token := strings.TrimSpace(os.Getenv("KORE_PLUGIN_TOKEN"))
	if socket == "" || id == "" || token == "" {
		return false, "内核受控通道不可用（缺 KORE_KERNEL_SOCK / KORE_PLUGIN_ID / KORE_PLUGIN_TOKEN）；" +
			"怎么办：由内核启动本插件后重试，或在「网站」页对该站点点一次「保存」以重建配置。"
	}
	// 先校验再重载：校验失败就停（不把坏配置 reload 进 nginx）。
	testOK, testDetail := postSiteAction(socket, id, token, siteConfigTestAction, domain)
	if !testOK {
		return false, testDetail
	}
	reloadOK, reloadDetail := postSiteAction(socket, id, token, siteConfigReloadAction, domain)
	if !reloadOK {
		return false, reloadDetail
	}
	return true, ""
}

// postSiteAction 经内核受控通道请求 site 插件执行一个 root 动作。
//
// domain 只用于错误文案（nginx-test / nginx-reload 是全局动作，不接收追加参数，
// 通道请求的 action_id 才是唯一入口），不进 argv。
func postSiteAction(socket, id, token, actionID, domain string) (bool, string) {
	body, err := json.Marshal(struct {
		ActionID string `json:"action_id"`
	}{ActionID: actionID})
	if err != nil {
		return false, "构造通道请求失败：" + err.Error()
	}
	client := newKernelChannelClient(socket)
	request, err := http.NewRequest(http.MethodPost, "http://"+siteRootActionHost+siteRootActionPath, strings.NewReader(string(body)))
	if err != nil {
		return false, "构造通道请求失败：" + err.Error()
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(request)
	if err != nil {
		return false, "调用 site 受控通道失败：" + err.Error() +
			"；怎么办：确认内核在跑后重试，或到「网站」页手工保存该站点配置。"
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Sprintf("site 受控通道返回 HTTP %d；怎么办：确认 site 插件已安装并启用后重试，"+
			"或到「网站」页手工保存该站点配置。", resp.StatusCode)
	}
	var out siteChannelOutput
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return false, "解析 site 通道响应失败：" + err.Error()
	}
	if out.ExitCode != 0 {
		detail := strings.Join(strings.Fields(out.Stderr), " ")
		if len(detail) > 200 {
			detail = detail[:200]
		}
		label := "校验"
		if actionID == siteConfigReloadAction {
			label = "重载"
		}
		return false, fmt.Sprintf("site 侧 %s 失败（退出码 %d）：%s；怎么办：查看 nginx 错误日志，"+
			"或到「网站」页对该站点手工保存配置。", label, out.ExitCode, detail)
	}
	return true, ""
}

// probeSiteHTTP 探测站点本机可用性：只连 127.0.0.1 的 80/443，不出网。
func probeSiteHTTP(domain string) (int, string) {
	client := &http.Client{
		Timeout: siteProbeTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	var lastErr string
	for _, scheme := range []string{"http", "https"} {
		request, err := http.NewRequest(http.MethodGet, scheme+"://127.0.0.1/", nil)
		if err != nil {
			lastErr = err.Error()
			continue
		}
		// Host 头带域名：nginx 按 server_name 分流，这样探到的才是该站点。
		request.Host = domain
		resp, err := client.Do(request)
		if err != nil {
			lastErr = err.Error()
			continue
		}
		_ = resp.Body.Close()
		return resp.StatusCode, ""
	}
	return 0, lastErr
}
