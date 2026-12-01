package backupop

import (
	"context"
	"net"
	"net/http"
)

// 内核受控通道的 HTTP client：与 site / firewall / waf 插件同一形态（UDS + 虚拟 Host）。
//
// 本插件只用它做一件事：请 site 插件校验并重载某个站点的配置（不写配置、不执行命令）。
// 通道本身由内核做三重校验（bearer + SO_PEERCRED uid/pid + 能力），插件侧不扩权。
func newKernelChannelClient(socket string) *http.Client {
	dialer := &net.Dialer{Timeout: siteChannelTimeout}
	return &http.Client{
		Timeout: siteChannelTimeout,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", socket)
			},
			DisableKeepAlives: true,
		},
	}
}
