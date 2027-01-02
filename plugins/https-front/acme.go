// SPDX-License-Identifier: Apache-2.0
//
// Copyright (C) 2026 plainfate <https://github.com/plainfate>
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// HTTPS 网关插件：在面板前面终结 TLS（自签 / 已有证书 / Let's Encrypt ACME），
// 把流量反代回面板的 HTTP 端口，让面板无需内置 TLS 即可获得 HTTPS 访问。
//
// 通过面板侧边栏「HTTPS 网关」菜单进入配置页（插件端口 /p/https-front/），
// 保存配置后插件自动重启生效；TLS 启动失败时进程保持存活，方便改配置。
//
// 使用前提（写入 <安装目录>/etc/.env）：
//
//	LISTEN_ADDR=127.0.0.1:8787   # 面板只监听本机，本插件作为唯一对外入口
//	PANEL_TRUST_PROXY=1          # 信任本插件的 X-Forwarded-*（Secure cookie/HSTS/CSRF）
//
// 配置：<安装目录>/etc/https-front/config.yaml（配置页保存后由插件自动写回）
// 参考实现：Caddy / golang.org/x/crypto/acme/autocert 的 ACME 处理方式。
package main

import (
	"fmt"
	"path/filepath"
	"time"
)

// acmeRenewWarnDays 与 autocert 的续期窗口对齐：autocert 在剩余 min(30 天, 证书有效期 1/3)
// 时开始续期（见 Manager.RenewBefore 的默认值），Let's Encrypt 签的是 90 天证书，即 30 天。
// 只有进入这个窗口，「该续期了却没有新证书」才是有意义的判断。
const acmeRenewWarnDays = 30

// acmeCheckInterval 观察间隔：续期窗口有 30 天，几小时一次的检查足够及时发现失败，
// 又不会频繁读盘。
const acmeCheckInterval = 6 * time.Hour

// watchACMERenewal 定期观察 ACME 证书文件，推断自动续期是否失败。
//
// 为什么只能「推断」：autocert.Manager 暴露的字段只有 Prompt/Cache/HostPolicy/RenewBefore/
// Client/Email，续期由内部的 startRenew 完成，既没有失败回调也不导出续期状态
// （见 golang.org/x/crypto/acme/autocert 的 Manager 定义）。
// 因此这里退一步：证书已进入 30 天续期窗口，而观察到的文件指纹与上次相同时，
// 认为「该续期了却没有新证书」，在 /api/status 里给出中文警告，让用户去查 80 端口与 DNS。
func watchACMERenewal(cacheDir string, domains []string, state *runtimeState, interval time.Duration) {
	if interval <= 0 {
		interval = time.Hour
	}
	prev := make(map[string]string) // 域名 -> 上次观察到的证书文件指纹
	seen := make(map[string]bool)   // 是否已有过一次观察（第一次只能当基线）
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		warn := ""
		for _, d := range domains {
			pemPath := filepath.Join(cacheDir, d)
			stamp := fileFingerprint(pemPath)
			notAfter, ok := certNotAfter(pemPath)
			if !ok {
				// 还没签发过（首次启动、域名尚未访问）：没有可判断的依据
				delete(prev, d)
				continue
			}
			daysLeft := int(time.Until(notAfter).Hours() / 24)
			unchanged := seen[d] && prev[d] == stamp
			if msg := acmeRenewalWarning(daysLeft, unchanged, seen[d]); msg != "" && warn == "" {
				warn = msg
			}
			prev[d] = stamp
			seen[d] = true
		}
		state.setWarn(warn)
		<-ticker.C
	}
}

// acmeRenewalWarning 判断单个域名是否疑似续期失败，返回中文提示（空串表示正常）。
// 独立成纯函数，方便单测覆盖判定边界（是否进入窗口 / 是否有基线 / 文件是否变化）。
func acmeRenewalWarning(daysLeft int, unchanged, hasBaseline bool) string {
	if daysLeft >= acmeRenewWarnDays || !hasBaseline || !unchanged {
		// 还没进续期窗口；或第一次观察只能记录基线；或文件变了说明续期刚刚发生
		return ""
	}
	if daysLeft < 0 {
		return "证书已过期，自动续期似乎未成功，请检查 80 端口与域名解析"
	}
	return fmt.Sprintf("证书将在 %d 天后过期，自动续期似乎未成功，请检查 80 端口与域名解析", daysLeft)
}
