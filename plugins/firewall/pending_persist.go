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

package main

// 未确认变更的持久化与启动恢复。
//
// 背景：防火墙写操作「应用 → 30 秒内确认，否则自动回滚」的 pending 原先只在内存里。
// 如果插件在这 30 秒内崩溃、被面板空闲回收、或用户重启了面板/机器，内存中的 pending
// 就没了，用户永远不会收到回滚。误删 SSH 放行规则时，这意味着永久把自己关在门外。
//
// 方案：apply 成功时把恢复所需数据原子写入 <stateDir>/rollback/<id>.json；
// 确认或回滚成功后删除；插件启动时扫描：
//   - 已过期：立即按快照回滚（异步执行，不阻塞端口监听）；
//   - 未过期：重新武装剩余时间的计时器，仍可通过接口确认/回滚；
//   - 记录损坏：改名 .corrupt 留证，不阻塞启动。

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// persistedPending 是落盘的未确认变更（pending 的可序列化形态）。
type persistedPending struct {
	ID        string    `json:"id"`
	Backend   string    `json:"backend"`
	Snap      snapshot  `json:"snap"`
	Applied   []Rule    `json:"applied"`
	Target    string    `json:"target"`
	Level     string    `json:"level"`
	At        time.Time `json:"at"`
	ExpiresAt time.Time `json:"expires_at"`
}

func pendingStoreDir() string {
	if stateDir == "" {
		return ""
	}
	return filepath.Join(stateDir, "rollback")
}

// persistPending 把一次未确认变更写入磁盘（临时文件 + rename 原子替换）。
// 返回错误时调用方必须告诉用户：内存里的 30 秒回滚仍然有效，但进程崩溃后无法恢复。
func persistPending(p *pending, expiresAt time.Time) error {
	dir := pendingStoreDir()
	if dir == "" || p == nil || p.id == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("[%s] 创建回滚记录目录失败: %v", pluginName, err)
		return err
	}
	data, err := json.MarshalIndent(persistedPending{
		ID: p.id, Backend: p.backend, Snap: p.snap, Applied: p.applied,
		Target: p.target, Level: p.level, At: p.at, ExpiresAt: expiresAt,
	}, "", "  ")
	if err != nil {
		log.Printf("[%s] 序列化回滚记录失败: %v", pluginName, err)
		return err
	}
	tmp := filepath.Join(dir, p.id+".json.tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		log.Printf("[%s] 写入回滚记录失败: %v", pluginName, err)
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, p.id+".json")); err != nil {
		if rmErr := os.Remove(tmp); rmErr != nil && !os.IsNotExist(rmErr) {
			log.Printf("[%s] 清理回滚记录临时文件失败: %v", pluginName, rmErr)
		}
		log.Printf("[%s] 保存回滚记录失败: %v", pluginName, err)
		return err
	}
	return nil
}

// removePersistedPending 删除已确认/已回滚的记录（不存在不算错误）。
func removePersistedPending(id string) {
	dir := pendingStoreDir()
	if dir == "" || id == "" {
		return
	}
	if err := os.Remove(filepath.Join(dir, id+".json")); err != nil && !os.IsNotExist(err) {
		log.Printf("[%s] 清理回滚记录失败: %v", pluginName, err)
	}
}

// recoverPending 在插件启动时恢复未确认变更。
func (s *server) recoverPending() {
	dir := pendingStoreDir()
	if dir == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("[%s] 读取回滚记录目录失败: %v", pluginName, err)
		}
		return
	}
	now := time.Now()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			log.Printf("[%s] 读取回滚记录失败 %s: %v", pluginName, path, err)
			continue
		}
		var rec persistedPending
		if err := json.Unmarshal(data, &rec); err != nil || rec.ID == "" {
			log.Printf("[%s] 回滚记录损坏，已忽略: %s", pluginName, path)
			if renameErr := os.Rename(path, path+".corrupt"); renameErr != nil {
				log.Printf("[%s] 损坏回滚记录改名失败（%s）: %v", pluginName, path, renameErr)
			}
			continue
		}
		p := &pending{
			id: rec.ID, backend: rec.Backend, snap: rec.Snap, applied: rec.Applied,
			target: rec.Target, level: rec.Level, at: rec.At,
		}
		expiresAt := rec.ExpiresAt
		if expiresAt.IsZero() {
			expiresAt = rec.At.Add(rollbackWindow)
		}
		if !now.Before(expiresAt) {
			log.Printf("[%s] 发现过期未确认的变更 %s，立即回滚", pluginName, rec.ID)
			// 不阻塞端口监听：回滚可能涉及多次系统命令。
			go s.autoRollback(p)
			continue
		}
		s.rolls.add(p)
		s.armRollbackAfter(p, time.Until(expiresAt))
		log.Printf("[%s] 恢复未确认变更 %s（还剩 %s）", pluginName, rec.ID,
			time.Until(expiresAt).Round(time.Second))
	}
}

// recoverPendingWithTimeout 便于测试/调用方控制整体等待时间：同步等待恢复 goroutine 完成。
// 生产路径使用 recoverPending（异步）；测试可调用本函数等待。
func (s *server) recoverPendingSync(ctx context.Context) {
	dir := pendingStoreDir()
	if dir == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	now := time.Now()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var rec persistedPending
		if err := json.Unmarshal(data, &rec); err != nil || rec.ID == "" {
			continue
		}
		p := &pending{
			id: rec.ID, backend: rec.Backend, snap: rec.Snap, applied: rec.Applied,
			target: rec.Target, level: rec.Level, at: rec.At,
		}
		expiresAt := rec.ExpiresAt
		if expiresAt.IsZero() {
			expiresAt = rec.At.Add(rollbackWindow)
		}
		if now.Before(expiresAt) {
			continue
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.autoRollback(p)
		}()
		select {
		case <-done:
		case <-ctx.Done():
			return
		}
	}
}
