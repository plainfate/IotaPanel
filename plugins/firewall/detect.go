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

package plugin

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"
)

// 后端标识。空串表示「这台机器上没有可用的防火墙」，页面据此进入只读降级模式。
const (
	backendUFW       = "ufw"
	backendNFT       = "nftables"
	backendIPTables  = "iptables"
	backendFirewalld = "firewalld"
)

// probeTTL 是探测结果的缓存时长：装完防火墙不必重启插件（30 秒后自动重探），
// 但也不必每个请求都去 exec 四次（页面每几秒轮询一次状态就会很浪费）。
// 做成变量是为了测试能把它改成 0，强制每次都重新探测。
var probeTTL = 30 * time.Second

// probeResult 是一次探测的结论。
type probeResult struct {
	Kind   string    // 选中的后端；空 = 没有可用后端
	Bin    string    // 实际找到的可执行文件名
	Detail string    // 探测到的现场信息（例如 ufw status 的第一行）
	Reason string    // Kind 为空时的人话解释 + 下一步怎么办
	Tried  []string  // 依次找过哪些命令（降级时告诉用户我们确实努力找过了）
	At     time.Time // 探测时间（缓存用）
}

// candidate 是一个待探测的后端。
//
// probe 里那条命令不只是「检查命令存不存在」：装了 ufw 但没启用的机器上，
// 真正在过滤流量的往往是 nft/iptables，所以还要看它是不是真的在跑。
type candidate struct {
	kind string
	bin  string
	args []string
}

var probeOrder = []candidate{
	{kind: backendUFW, bin: "ufw", args: []string{"status"}},
	{kind: backendNFT, bin: "nft", args: []string{"list", "tables"}},
	{kind: backendIPTables, bin: "iptables", args: []string{"-S"}},
	{kind: backendFirewalld, bin: "firewall-cmd", args: []string{"--state"}},
}

// detectBackend 按 ufw → nft → iptables → firewalld 的顺序找第一个真能用的后端。
//
// 只认「一套」是有意的：同时往 nft 和 iptables 里写规则，等于让两套规则集互相打架，
// 出问题时没人能说清是哪条规则先命中的。
func detectBackend(ctx context.Context, run runner) probeResult {
	res := probeResult{At: time.Now()}
	if runtime.GOOS != "linux" {
		res.Reason = fmt.Sprintf("当前系统是 %s：防火墙插件只支持 Linux 上的 ufw / nftables / iptables / firewalld。"+
			"这个平台上不做任何防火墙操作（也不会试图去找命令），服务器请部署到 Linux。", runtime.GOOS)
		return res
	}

	var weak *probeResult // 「装了但没启用」的兜底候选（目前只有 ufw 会出现这种情况）
	for _, c := range probeOrder {
		res.Tried = append(res.Tried, c.bin)
		if _, err := run.LookPath(c.bin); err != nil {
			continue
		}
		out, err := run.Run(ctx, c.bin, c.args...)
		if err != nil {
			continue
		}
		lower := strings.ToLower(out)
		pr := probeResult{Kind: c.kind, Bin: c.bin, Detail: firstLine(out), At: time.Now()}
		switch c.kind {
		case backendUFW:
			// ufw 装了但处于 inactive：先记下来，继续往后找真正在生效的那套。
			// 否则我们往 nft 加的规则，会在用户某天 `ufw enable` 时被整表接管掉。
			if strings.Contains(lower, "inactive") {
				if weak == nil {
					pr.Detail = "ufw 已安装但当前未启用"
					weak = &pr
				}
				continue
			}
		case backendFirewalld:
			// firewall-cmd --state 输出 running / not running
			if !strings.Contains(lower, "running") {
				continue
			}
		}
		return pr
	}
	if weak != nil {
		return *weak
	}
	res.Reason = "未检测到受支持的防火墙：依次找过 ufw、nft、iptables、firewall-cmd，都没装或不能用。" +
		"面板不会替你猜该动哪一套规则，所以这里只读展示端口占用情况。" +
		"要管理防火墙，请先在系统里装一个（例如 Ubuntu/Debian 上 apt install ufw）。"
	return res
}

func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return clip(t, 120)
		}
	}
	return ""
}

// prober 带缓存地探测后端。
type prober struct {
	mu     sync.Mutex
	cached probeResult
	has    bool
	ttl    time.Duration // 0 = 用包级 probeTTL
}

// get 走缓存（页面轮询状态时用）。
func (p *prober) get(ctx context.Context, run runner) probeResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	ttl := p.ttl
	if ttl == 0 {
		ttl = probeTTL
	}
	if p.has && time.Since(p.cached.At) < ttl {
		return p.cached
	}
	p.cached = detectBackend(ctx, run)
	p.has = true
	return p.cached
}

// fresh 跳过缓存重新探测。
//
// 变更（apply）必须用它：用户看到的页面是基于某个后端渲染的，
// 如果这期间系统里多装/启用了另一套防火墙，我们得当场发现并让用户刷新，
// 而不是把规则写进另一套里去。
func (p *prober) fresh(ctx context.Context, run runner) probeResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cached = detectBackend(ctx, run)
	p.has = true
	return p.cached
}

// backendLabel 是界面上「后端：…」后面那段说明。
func backendLabel(pr probeResult) string {
	switch pr.Kind {
	case backendNFT:
		return "nftables（独立表 " + nftFamily + " " + nftTable + "）"
	case backendIPTables:
		return "iptables（独立链 " + iptChainIn + " / " + iptChainOut + "）"
	case backendUFW:
		return "ufw（用 ufw 自己的命令管理）"
	case backendFirewalld:
		return "firewalld（用 firewall-cmd 管理）"
	default:
		return ""
	}
}
