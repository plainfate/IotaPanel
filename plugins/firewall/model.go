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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
)

// 动作与协议的取值。用字符串而不是 iota 枚举，是为了让审计日志与 API 一眼能读懂。
const (
	actionAllow = "allow"
	actionDeny  = "deny"

	protoTCP = "tcp"
	protoUDP = "udp"
	protoAny = "any"
)

// Rule 是一条防火墙规则（界面/API 的公共模型）。
//
// Handle 与 Chain 故意不写进 JSON：它们是某个后端内部的定位符号（nft 的 handle、
// iptables 的规则序号），换个后端就没意义；暴露给前端只会诱导页面自己去拼命令。
type Rule struct {
	ID       string `json:"id"`
	Action   string `json:"action"`
	Proto    string `json:"proto"`
	Port     string `json:"port"`
	Source   string `json:"source"`
	Comment  string `json:"comment"`
	Managed  bool   `json:"managed"`
	Hits     int64  `json:"hits"`
	HasHits  bool   `json:"has_hits"`
	Raw      string `json:"raw,omitempty"`
	Handle   string `json:"-"`
	Chain    string `json:"-"`
	RuleNum  int    `json:"-"` // iptables：-A 行在链里的序号（1 起），删除靠它精确命中
	IsPolicy bool   `json:"-"` // 是否「默认策略」那条兜底规则（不当作普通规则展示）
}

// Command 是一条「可预览、可断言、可执行」的命令。
//
// 只存 argv，永远不拼成 shell 字符串：端口、来源这些字段虽然已经校验过，
// 但只要有一处拼字符串，`;`、`$()`、反引号就迟早会顺着某个输入混进来。
type Command struct {
	Name string
	Args []string
}

// String 只用于界面预览与审计（给人看），执行一律走 Name + Args。
func (c Command) String() string {
	parts := make([]string, 0, len(c.Args)+1)
	parts = append(parts, shellQuote(c.Name))
	for _, a := range c.Args {
		parts = append(parts, shellQuote(a))
	}
	return strings.Join(parts, " ")
}

// shellQuote 只在「展示」时加引号，让预览和用户会敲的命令长得一样。
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if !strings.ContainsAny(s, " \t\"'\\$`*?;&|<>()[]{}!~#") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

var (
	portNumberRe = regexp.MustCompile(`^[0-9]{1,5}$`)
	portRangeRe  = regexp.MustCompile(`^[0-9]{1,5}:[0-9]{1,5}$`)
)

const (
	maxPort    = 65535
	maxComment = 120
)

// normalizeRule 校验并规范化用户输入。
//
// 命令参数化只解决「怎么执行」，不解决「输入本身是不是合法端口」：
// 端口/来源在拼成 argv 之前必须是干净的字面量，否则 nft 会把 `22 accept`
// 当成两条语句的一部分（CLI 是按空格把 argv 重新拼起来的）。
func normalizeRule(in Rule) (Rule, error) {
	out := in
	out.Action = strings.ToLower(strings.TrimSpace(in.Action))
	switch out.Action {
	case actionAllow, actionDeny:
	default:
		return Rule{}, fmt.Errorf("动作只能是「放行」或「拒绝」")
	}

	out.Proto = strings.ToLower(strings.TrimSpace(in.Proto))
	if out.Proto == "" {
		out.Proto = protoTCP
	}
	switch out.Proto {
	case protoTCP, protoUDP, protoAny:
	default:
		return Rule{}, fmt.Errorf("协议只能是 tcp、udp 或 any（任何协议）")
	}

	port, err := normalizePort(in.Port)
	if err != nil {
		return Rule{}, err
	}
	out.Port = port

	source, err := normalizeSource(in.Source)
	if err != nil {
		return Rule{}, err
	}
	out.Source = source

	out.Comment = strings.TrimSpace(in.Comment)
	if strings.ContainsAny(out.Comment, "\n\r\"\\") {
		return Rule{}, fmt.Errorf("备注里不能有换行、双引号或反斜杠")
	}
	if len(out.Comment) > maxComment {
		return Rule{}, fmt.Errorf("备注太长（最多 %d 个字）", maxComment)
	}

	out.ID = ruleID(out)
	out.Handle, out.RuleNum = "", 0
	return out, nil
}

func normalizePort(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", nil
	}
	// 顺手接受 1000-2000 的写法：人在网页上更习惯用连字符，别逼他记住冒号。
	p = strings.ReplaceAll(p, "-", ":")
	p = strings.ReplaceAll(p, "–", ":")
	switch {
	case portNumberRe.MatchString(p):
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > maxPort {
			return "", fmt.Errorf("端口要在 1–%d 之间", maxPort)
		}
		return strconv.Itoa(n), nil
	case portRangeRe.MatchString(p):
		lo, hi, _ := strings.Cut(p, ":")
		loN, err1 := strconv.Atoi(lo)
		hiN, err2 := strconv.Atoi(hi)
		if err1 != nil || err2 != nil || loN < 1 || hiN > maxPort || loN > hiN {
			return "", fmt.Errorf("端口段要写成 1000:2000 这样，且前面的数字不能大于后面的，范围 1–%d", maxPort)
		}
		return strconv.Itoa(loN) + ":" + strconv.Itoa(hiN), nil
	}
	return "", fmt.Errorf("端口只能填数字（如 22）、端口段（如 1000:2000），或者留空表示全部端口")
}

func normalizeSource(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if strings.Contains(s, "/") {
		_, network, err := net.ParseCIDR(s)
		if err != nil {
			return "", fmt.Errorf("来源地址要写成 IP（如 10.0.0.5）或网段（如 192.168.31.0/24）")
		}
		return network.String(), nil
	}
	ip := net.ParseIP(s)
	if ip == nil {
		return "", fmt.Errorf("来源地址要写成 IP（如 10.0.0.5）或网段（如 192.168.31.0/24），留空表示任何来源")
	}
	// 单个 IP 统一补成单主机网段：各后端对裸 IP 的接受度不一样（iptables 要 /32 才稳），
	// 统一之后「预览里看到的」和「真正下发到后端的」就是同一个东西。
	if v4 := ip.To4(); v4 != nil {
		return v4.String() + "/32", nil
	}
	return ip.String() + "/128", nil
}

// ruleID 按规则内容算稳定 ID：同样的规则永远是同一个 ID，
// 这样「面板加过哪些规则」这件事可以跨重启记住（不依赖后端能不能读回备注）。
func ruleID(r Rule) string {
	sum := sha256.Sum256([]byte(specKey(r)))
	return hex.EncodeToString(sum[:])[:12]
}

func specKey(r Rule) string {
	port := r.Port
	if port == "" {
		port = "*"
	}
	source := r.Source
	if source == "" {
		source = "any"
	}
	return strings.Join([]string{r.Action, r.Proto, port, source}, "|")
}

// sameSpec 忽略 ID/备注，只比「这条规则到底放行/拒绝了什么」。
func sameSpec(a, b Rule) bool { return specKey(a) == specKey(b) }

// auditTarget 是审计日志里 target 字段的样子（设计稿 §1.2 的例子：allow 192.168.31.0/24 -> 22/tcp）。
func (r Rule) auditTarget() string {
	source := r.Source
	if source == "" {
		source = "any"
	}
	var dst string
	switch {
	case r.Port != "":
		dst = r.Proto + "/" + r.Port
	case r.Proto != protoAny:
		dst = r.Proto + "/*"
	default:
		dst = "*"
	}
	return r.Action + " " + source + " -> " + dst
}

// human 是界面上的一句话解释：宁可啰嗦一点，也不要让用户去猜 `any -> 22/tcp accept`。
func (r Rule) human() string {
	var b strings.Builder
	if r.Action == actionDeny {
		b.WriteString("拒绝 ")
	} else {
		b.WriteString("放行 ")
	}
	if r.Source == "" {
		b.WriteString("任何来源")
	} else {
		b.WriteString("只允许来自 " + r.Source + " 的访问")
	}
	protoName := r.protoName()
	switch {
	case r.Port == "":
		b.WriteString("，连本机的所有端口（" + protoName + "）")
	case strings.Contains(r.Port, ":"):
		lo, hi, _ := strings.Cut(r.Port, ":")
		b.WriteString("，连 " + lo + "–" + hi + " 这一段端口（" + protoName + "）")
	default:
		b.WriteString("，连 " + r.Port + " 端口（" + protoName + "）")
	}
	if r.Comment != "" {
		b.WriteString("——" + r.Comment)
	}
	return b.String()
}

func (r Rule) protoName() string {
	switch r.Proto {
	case protoTCP:
		return "TCP"
	case protoUDP:
		return "UDP"
	default:
		return "TCP 或 UDP"
	}
}

// portRange 把内部写法 1000:2000 转成某个后端要的分隔符。
func (r Rule) portRange(sep string) string {
	return strings.ReplaceAll(r.Port, ":", sep)
}

// isIPv6 判断来源是不是 IPv6（各后端要选不同的匹配关键字/二进制）。
func (r Rule) isIPv6() bool { return strings.Contains(r.Source, ":") }

// clip 截断长文本（命令输出可能很长，审计与界面都不能被它撑爆）。
func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
