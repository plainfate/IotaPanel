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
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 默认策略的取值。和 nft/iptables 的 accept/drop 对齐，ufw/firewalld 在各自后端里翻译。
const (
	policyAccept = "accept"
	policyDrop   = "drop"
)

// snapshot 是「应用之前」的现场：默认策略 + 面板托管的那批规则。
//
// 只备份自己那套（自己的表/链/自己的规则清单）：恢复时也只动这些，
// 系统里别人的规则集不会被我们重写一遍——这正是「删面板规则 = 精确删除」的前提。
type snapshot struct {
	Backend    string    `json:"backend"`
	DefaultIn  string    `json:"default_in"`
	DefaultOut string    `json:"default_out"`
	Rules      []Rule    `json:"rules"`
	At         time.Time `json:"at"`
}

// backend 是后端适配层的统一抽象。
//
// 所有方法都只「生成命令」（Plan*）或「读取现状」（List/DefaultPolicy），
// 真正的执行统一交给 server.runCommands：这样界面的命令预览、单测断言、
// 审计里的命令清单用的是同一份数据，不存在「预览一套、执行另一套」。
type backend interface {
	Name() string  // 短标识，写进审计
	Label() string // 界面上的说明（含独立表/链名）
	List(ctx context.Context) ([]Rule, error)
	// PlanEnsure 生成「把自己那套表/链建起来」的幂等命令（已经存在就返回空）。
	PlanEnsure(ctx context.Context) ([]Command, error)
	PlanAdd(r Rule) ([]Command, error)
	PlanDelete(r Rule) ([]Command, error)
	DefaultPolicy(ctx context.Context) (in, out string, err error)
	PlanDefaultPolicy(in, out string) ([]Command, []string, error)
	PlanRestore(snap snapshot, current []Rule) ([]Command, error)
	PlanPersist(ctx context.Context) ([]Command, error)
	// PersistHint 说明这个后端怎么持久化（持久化不是面板自己写文件，得讲清楚）。
	PersistHint() string
}

func newBackend(kind string, run runner) backend {
	switch kind {
	case backendNFT:
		return &nftBackend{run: run}
	case backendIPTables:
		return &iptablesBackend{run: run}
	case backendUFW:
		return &ufwBackend{run: run}
	case backendFirewalld:
		return &firewalldBackend{run: run}
	}
	return nil
}

// ruleStore 记住「哪些规则是面板加的」。
//
// 为什么需要它：ufw 的 `status numbered` 读不回我们写的标记，firewalld 的某些规则形态也一样；
// 只靠命令行回显分不清「面板加的」和「管理员手工加的」，而删错别人的规则是不可接受的。
// 面板自己记一份清单，删除就只删清单里的，绝不碰清单外的。
type ruleStore struct {
	dir string
	mu  sync.Mutex
}

type storeFile struct {
	Version int    `json:"version"`
	Backend string `json:"backend"`
	Rules   []Rule `json:"rules"`
}

func (s *ruleStore) path(kind string) string {
	return filepath.Join(s.dir, "state-"+kind+".json")
}

// Load 读某个后端下「面板托管」的规则；文件不存在 = 还没加过规则（不是错误）。
func (s *ruleStore) Load(kind string) []Rule {
	if s == nil || s.dir == "" || kind == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := os.ReadFile(s.path(kind))
	if err != nil {
		return nil
	}
	var f storeFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil
	}
	return f.Rules
}

// Save 原子写回清单：先写临时文件再 rename，避免掉电时留下半个 JSON。
func (s *ruleStore) Save(kind string, rules []Rule) error {
	if s == nil || s.dir == "" || kind == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return err
	}
	clean := make([]Rule, 0, len(rules))
	for _, r := range rules {
		clean = append(clean, Rule{ID: r.ID, Action: r.Action, Proto: r.Proto, Port: r.Port, Source: r.Source, Comment: r.Comment, Managed: true})
	}
	data, err := json.MarshalIndent(storeFile{Version: 1, Backend: kind, Rules: clean}, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path(kind) + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path(kind))
}

// lookup 在清单里按规格找规则（用于读回备注、判断托管状态）。
func lookup(rules []Rule, r Rule) (Rule, bool) {
	for _, x := range rules {
		if sameSpec(x, r) {
			return x, true
		}
	}
	return Rule{}, false
}

// without 从清单里去掉一条规则。
func without(rules []Rule, r Rule) []Rule {
	out := make([]Rule, 0, len(rules))
	for _, x := range rules {
		if sameSpec(x, r) {
			continue
		}
		out = append(out, x)
	}
	return out
}

// policyWord 把 accept/drop 翻成界面上的「允许 / 拒绝」。
func policyWord(p string) string {
	if p == policyDrop {
		return "拒绝"
	}
	return "允许"
}

func validPolicy(p string) bool { return p == policyAccept || p == policyDrop }

var (
	errPolicyValue    = errors.New("默认策略只能是 accept（允许）或 drop（拒绝）")
	errPolicyBothDrop = errors.New("入站和出站不能同时设为「拒绝」：那样机器连 DNS、软件更新都发不出去，等于把服务器锁死")
)

// ensurePolicy 规范默认策略入参。
func normalizePolicy(in, out string) (string, string, error) {
	in = strings.ToLower(strings.TrimSpace(in))
	out = strings.ToLower(strings.TrimSpace(out))
	if !validPolicy(in) || !validPolicy(out) {
		return "", "", errPolicyValue
	}
	if in == policyDrop && out == policyDrop {
		// 进出都 drop 等于自己把机器锁死（连 DNS、更新都出不去），在面板上永远不该被允许。
		return "", "", errPolicyBothDrop
	}
	return in, out, nil
}
