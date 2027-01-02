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

// firewall 插件：用面板管理防火墙规则（ufw / nftables / iptables / firewalld）。
//
// 设计取舍（为什么这么写）：
//   - 只认一套后端：探测到 ufw / nft / iptables / firewalld 中的哪一个，就只操作那一个。
//     同时往两套里写规则，等于让两套规则集互相打架，出问题时没人说得清是谁先命中。
//   - nftables 用独立的表 inet iotapanel、iptables 用独立的链 IOTAPANEL：
//     自己的抽屉自己管，删除就是精确删一条，绝不重写别人的规则集。
//   - 命令生成（Plan*）与执行（runCommands）严格分离：界面上的「命令预览」、单测断言、
//     审计里的命令清单用的是同一份数据，不存在「预览一套、执行另一套」。
//   - 任何写操作都先快照 + 30 秒倒计时，不确认就自动恢复：
//     防火墙改错会直接把自己关在门外，靠人点确认不保险，得有时间兜底。
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// saveSnapshot 把快照另存一份到磁盘：内存里的够回滚用，磁盘这份是给人排查用的
// （进程崩了以后，能知道「出事前到底长什么样」）。
func saveSnapshot(id string, snap snapshot) {
	if stateDir == "" {
		return
	}
	dir := filepath.Join(stateDir, "snapshots")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("[%s] 创建快照目录失败: %v", pluginName, err)
		return
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		log.Printf("[%s] 序列化快照失败: %v", pluginName, err)
		return
	}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), data, 0o600); err != nil {
		log.Printf("[%s] 写入快照失败（%s）: %v", pluginName, id, err)
	}
}

// current 用缓存里的探测结果（页面轮询状态时用）。
func (s *server) current(ctx context.Context) (backend, probeResult) {
	pr := s.probe.get(ctx, s.run)
	return s.backendOf(pr)
}

// probeNow 跳过缓存重新探测，并复核「用户提交时看到的后端」是否还是现在这个。
func (s *server) probeNow(ctx context.Context) (backend, probeResult) {
	pr := s.probe.fresh(ctx, s.run)
	return s.backendOf(pr)
}

func (s *server) backendOf(pr probeResult) (backend, probeResult) {
	if s.forceKind != "" {
		pr = probeResult{Kind: s.forceKind, Bin: s.forceKind, Detail: "测试注入的后端"}
	}
	if pr.Kind == "" {
		return nil, pr
	}
	return newBackend(pr.Kind, s.run), pr
}

// runCommands 按顺序执行计划好的命令；任何一步失败都立刻停下。
//
// 防火墙是多条命令叠加出来的状态，继续往下跑只会让「恢复到哪一步」更难判断。
func (s *server) runCommands(ctx context.Context, cmds []Command) error {
	for _, c := range cmds {
		out, err := s.run.Run(ctx, c.Name, c.Args...)
		if err != nil {
			msg := clip(strings.TrimSpace(out), 300)
			if msg == "" {
				msg = err.Error()
			}
			return fmt.Errorf("执行 %s 失败：%s", c.String(), msg)
		}
	}
	return nil
}

func displayCommands(cmds []Command) []string {
	out := make([]string, 0, len(cmds))
	for _, c := range cmds {
		out = append(out, c.String())
	}
	return out
}

// sshPortsOf 取当前 SSH 端口（测试里可注入）。
func (s *server) sshPortsOf(ctx context.Context) []string {
	if s.sshPorts != nil {
		return s.sshPorts(ctx)
	}
	return detectSSHPorts(ctx, s.run)
}

// detectSSHPorts 找当前 SSH 端口：用来在「要删掉放行 SSH 的规则」时拦一下。
//
// 先看监听端口（最接近真相），拿不到再读 sshd_config；
// 都拿不到就按 22 保守处理——宁可多提醒一次，也不要放过一次把自己关在门外的操作。
func detectSSHPorts(ctx context.Context, run runner) []string {
	seen := map[string]bool{}
	var ports []string
	add := func(p string) {
		if p == "" || seen[p] {
			return
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > maxPort {
			return
		}
		seen[p] = true
		ports = append(ports, strconv.Itoa(n))
	}
	if out, err := run.Run(ctx, "ss", "-ltnp"); err == nil {
		for _, line := range strings.Split(out, "\n") {
			if !strings.Contains(line, "sshd") {
				continue
			}
			f := strings.Fields(line)
			if len(f) < 4 {
				continue
			}
			if i := strings.LastIndex(f[3], ":"); i >= 0 {
				add(f[3][i+1:])
			}
		}
	}
	if len(ports) == 0 {
		if f, err := os.Open("/etc/ssh/sshd_config"); err == nil {
			defer f.Close()
			buf := make([]byte, maxReadingFile)
			n, _ := f.Read(buf)
			for _, line := range strings.Split(string(buf[:n]), "\n") {
				t := strings.TrimSpace(line)
				if strings.HasPrefix(t, "#") {
					t = strings.TrimSpace(strings.TrimPrefix(t, "#"))
				}
				lower := strings.ToLower(t)
				if !strings.HasPrefix(lower, "port ") {
					continue
				}
				add(strings.TrimSpace(t[len("port "):]))
			}
		}
	}
	if len(ports) == 0 {
		add(defaultSSHPort)
	}
	sort.Strings(ports)
	return ports
}

// sshRisk 判断「删掉这条规则」会不会直接断掉当前的 SSH 连接。
func sshRisk(r Rule, sshPorts []string) string {
	if r.Action != actionAllow {
		return ""
	}
	if r.Proto != protoTCP && r.Proto != protoAny {
		return ""
	}
	for _, p := range sshPorts {
		port, err := strconv.Atoi(p)
		if err != nil {
			continue
		}
		if portCovers(r.Port, port) {
			return "这条规则正在放行 SSH 端口 " + p + "：删掉它，你现在这条连接（以及之后所有 SSH 登录）会立刻断开。" +
				"确认要这么做的话，勾上「我知道会断开连接」再提交。"
		}
	}
	return ""
}

func portCovers(spec string, port int) bool {
	if spec == "" {
		return true // 不限端口的规则也覆盖 SSH
	}
	if lo, hi, ok := strings.Cut(spec, ":"); ok {
		a, err1 := strconv.Atoi(lo)
		b, err2 := strconv.Atoi(hi)
		return err1 == nil && err2 == nil && port >= a && port <= b
	}
	n, err := strconv.Atoi(spec)
	return err == nil && n == port
}

// listeningPorts 是降级模式下唯一还能给用户的只读信息：本机在监听哪些端口。
func (s *server) listeningPorts(ctx context.Context) []string {
	out, err := s.run.Run(ctx, "ss", "-ltn")
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var ports []int
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[0] != "LISTEN" {
			continue
		}
		i := strings.LastIndex(f[3], ":")
		if i < 0 {
			continue
		}
		n, err := strconv.Atoi(f[3][i+1:])
		if err != nil || n < 1 || n > maxPort || seen[strconv.Itoa(n)] {
			continue
		}
		seen[strconv.Itoa(n)] = true
		ports = append(ports, n)
	}
	sort.Ints(ports)
	out2 := make([]string, 0, len(ports))
	for _, p := range ports {
		out2 = append(out2, strconv.Itoa(p))
	}
	return out2
}

// flagManaged 用「后端读回的标记 + 面板自己的清单」判断哪些规则是面板加的，
// 返回全部规则（包括系统里手工加的），只是把 Managed 标出来。
func (s *server) flagManaged(be backend, listed []Rule) []Rule {
	stored := s.store.Load(be.Name())
	out := make([]Rule, len(listed))
	copy(out, listed)
	for i := range out {
		if saved, ok := lookup(stored, out[i]); ok {
			out[i].Managed = true
			if saved.ID != "" {
				out[i].ID = saved.ID
			}
			if saved.Comment != "" {
				out[i].Comment = saved.Comment
			}
		}
	}
	return out
}

// markedManaged 只留面板托管的那批规则（快照与回滚只处理它们）。
func (s *server) markedManaged(be backend, listed []Rule) []Rule {
	all := s.flagManaged(be, listed)
	out := make([]Rule, 0, len(all))
	for _, x := range all {
		if x.Managed {
			out = append(out, x)
		}
	}
	return out
}

// findRule 在刚读到的列表里定位要操作的那条规则（拿到后端的句柄/序号）。
func findRule(listed []Rule, want Rule) (Rule, bool) {
	if want.ID != "" {
		for _, x := range listed {
			if x.ID == want.ID {
				return x, true
			}
		}
	}
	if normalized, err := normalizeRule(want); err == nil {
		for _, x := range listed {
			if sameSpec(x, normalized) {
				return x, true
			}
		}
	}
	return Rule{}, false
}
