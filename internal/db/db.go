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

// Package db 封装面板持久化存储（轻量 JSON 文件存储）。
//
// 设计取舍：最初使用 SQLite（modernc 纯 Go 驱动），但驱动使核心二进制
// 增大约 8MB、常驻内存多 2-3MB，与"极简"目标冲突。
// 现改为单一 JSON 文件（data/panel.json）：内存中维护 + 变更时原子写盘。
// 单管理员/单进程场景下足够安全，且把二进制体积与内存降到最低。
package db

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// DB 是持久化存储句柄。
type DB struct {
	mu     sync.Mutex
	path   string
	data   *storeData
	closed bool
	// warn 记录打开阶段的非致命异常（例如「主文件损坏、已从备份恢复」）。
	// 这些情况不该阻止面板启动，但必须让运维在启动日志里看见。
	warn string
}

// OpenWarning 返回打开存储时发生的非致命异常（无异常时为空串）。
func (d *DB) OpenWarning() string { return d.warn }

// storeData 是持久化数据的整体结构。
type storeData struct {
	Users    []User            `json:"users"`
	Plugins  []PluginRecord    `json:"plugins"`
	Sessions []Session         `json:"sessions"`
	Settings map[string]string `json:"settings"`
}

// User 用户记录。
type User struct {
	ID           int64  `json:"id"`
	Username     string `json:"username"`
	PasswordHash string `json:"password_hash"`
	Salt         string `json:"salt"`
	CreatedAt    string `json:"created_at"`
	LastLoginAt  string `json:"last_login_at"`
}

// PluginRecord 插件登记记录。
type PluginRecord struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Version     string `json:"version"`
	Author      string `json:"author"`
	Description string `json:"description"`
	Keepalive   bool   `json:"keepalive"`
	InstalledAt string `json:"installed_at"`
	Source      string `json:"source"`
}

// Session 登录会话记录（令牌只存 SHA-256 指纹，不存明文）。
type Session struct {
	ID        int64  `json:"id"`
	TokenHash string `json:"token_hash"`
	JTI       string `json:"jti"`
	Username  string `json:"username"`
	IP        string `json:"ip"`
	UserAgent string `json:"user_agent"`
	CreatedAt string `json:"created_at"`
	ExpiresAt string `json:"expires_at"`
	Revoked   bool   `json:"revoked"`
	API       bool   `json:"api"` // API 会话（如 MCP Agent）：不被单会话机制互踢
}

// Open 打开（或创建）存储文件。
func Open(home string) (*DB, error) {
	dataDir := filepath.Join(home, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dataDir, "panel.json")
	d := &DB{path: path, data: &storeData{Settings: map[string]string{}}}
	if data, err := os.ReadFile(path); err == nil {
		if uerr := json.Unmarshal(data, d.data); uerr != nil {
			// 主文件存在但损坏：回退到上一份备份。
			// 回退成功后必须把损坏文件改名留存（.corrupt）：否则下一次 save 会把
			// .bak 覆盖成这份坏数据，用户就再没有可回滚的完好副本了。
			bak, berr := os.ReadFile(path + ".bak")
			if berr != nil {
				return nil, fmt.Errorf("解析 panel.json 失败: %w（备份不可用: %v）", uerr, berr)
			}
			if uerr2 := json.Unmarshal(bak, d.data); uerr2 != nil {
				return nil, fmt.Errorf("解析 panel.json 失败: %w（备份同样损坏: %v）", uerr, uerr2)
			}
			corrupt := path + ".corrupt"
			if renameErr := os.Rename(path, corrupt); renameErr != nil {
				d.warn = fmt.Sprintf("panel.json 已损坏，已从备份恢复；但损坏文件改名失败（%v），请手动处理（原因: %v）",
					renameErr, uerr)
			} else {
				d.warn = fmt.Sprintf("panel.json 已损坏，已从备份恢复；损坏文件留存为 %s（原因: %v）",
					filepath.Base(corrupt), uerr)
			}
		}
	} else if data, err := os.ReadFile(path + ".bak"); err == nil {
		// 主文件缺失：回退到上一份备份
		if err := json.Unmarshal(data, d.data); err != nil {
			return nil, fmt.Errorf("解析 panel.json.bak 失败: %w", err)
		}
	}
	if d.data.Settings == nil {
		d.data.Settings = map[string]string{}
	}
	// 清理上次异常退出可能残留的临时文件（正常保存会 rename 掉，不会留下）
	_ = os.Remove(path + ".tmp")
	return d, nil
}

// Close 落盘并关闭。重复调用安全：退出路径上 defer 与显式调用可能同时存在。
func (d *DB) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	err := d.save()
	d.closed = true
	return err
}

// save 原子写盘（调用方须持锁）。
//
// 顺序很关键：先把新数据写进 .tmp 并 fsync，再把旧文件内容另存为 .bak，
// 最后 rename(.tmp → panel.json) 并 fsync 父目录（目录项也要落盘，见 syncDir）。
// 全程任何一步失败，panel.json 都还是旧的完好数据。
// 旧实现是「先 rename 主文件为 .bak，再写 .tmp」，一旦写 .tmp 失败（磁盘满、权限变化），
// 主文件已经消失，只剩备份可用——正是审计里点名的「主文件不存在的窗口」。
func (d *DB) save() error {
	if d.closed {
		return errors.New("数据库已关闭，拒绝写入")
	}
	data, err := json.MarshalIndent(d.data, "", "  ")
	if err != nil {
		return err
	}
	tmp := d.path + ".tmp"
	if err := writeFileSync(tmp, data, 0o600); err != nil {
		return err
	}
	// 备份失败不阻断本次保存（主文件仍是旧数据，rename 之后新数据才生效）
	if old, readErr := os.ReadFile(d.path); readErr == nil {
		_ = writeFileSync(d.path+".bak", old, 0o600)
	}
	if err := os.Rename(tmp, d.path); err != nil {
		return err
	}
	// rename 之后补一次父目录 fsync：writeFileSync 只保证数据落盘，rename 改的是目录项，
	// 目录项还在页缓存里，极端掉电后可能「数据和名字对不上」，原子写盘就名不副实。
	// 顺序与 .bak/.corrupt 语义不变：这里失败只报告错误，不再回滚（新数据已生效）。
	if err := syncDir(filepath.Dir(d.path)); err != nil {
		return fmt.Errorf("保存 %s 后同步父目录失败: %w", filepath.Base(d.path), err)
	}
	return nil
}

// writeFileSync 写文件并 fsync：rename 之前必须确保数据真的落盘，
// 否则断电后可能出现「文件名在、内容为空」的 0 字节 panel.json。
func writeFileSync(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Now 返回当前时间的 RFC3339 字符串（统一时间格式用）。
func Now() string { return time.Now().Format(time.RFC3339) }

// nextID 返回下一个可用 ID：取现有最大值 + 1。
// 旧实现是 len+1——删掉一条记录后新记录会复用被删者的 ID，
// 而日志、会话、邀请里可能已经引用过那个 ID。
func nextID(ids []int64) int64 {
	var max int64
	for _, id := range ids {
		if id > max {
			max = id
		}
	}
	return max + 1
}

// userIDsLocked 提取用户 ID 列表（配合 nextID 取下一个可用 ID）。
func userIDsLocked(users []User) []int64 {
	ids := make([]int64, 0, len(users))
	for _, u := range users {
		ids = append(ids, u.ID)
	}
	return ids
}

// ---------- 用户 ----------

// HasAdmin 判断是否已存在管理员（用于初始化向导与登录开关）。
func (d *DB) HasAdmin() (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.data.Users) > 0, nil
}

// CreateUser 写入一个新用户（username 唯一）。
func (d *DB) CreateUser(u User) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, existing := range d.data.Users {
		if existing.Username == u.Username {
			return fmt.Errorf("用户名已存在")
		}
	}
	u.ID = nextID(userIDsLocked(d.data.Users))
	if u.CreatedAt == "" {
		u.CreatedAt = Now()
	}
	d.data.Users = append(d.data.Users, u)
	return d.save()
}

// GetUserByName 按用户名查询用户；不存在时返回 error。
func (d *DB) GetUserByName(name string) (User, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, u := range d.data.Users {
		if u.Username == name {
			return u, nil
		}
	}
	return User{}, fmt.Errorf("用户不存在: %s", name)
}

// UpdatePassword 更新用户口令哈希与盐。
func (d *DB) UpdatePassword(username, hash, salt string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.data.Users {
		if d.data.Users[i].Username == username {
			d.data.Users[i].PasswordHash = hash
			d.data.Users[i].Salt = salt
			return d.save()
		}
	}
	return fmt.Errorf("用户不存在: %s", username)
}

// UpdateLastLogin 记录最近登录时间。
func (d *DB) UpdateLastLogin(username string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.data.Users {
		if d.data.Users[i].Username == username {
			d.data.Users[i].LastLoginAt = Now()
			return d.save()
		}
	}
	return fmt.Errorf("用户不存在: %s", username)
}

// UpdateUsername 修改用户名（事务内同步会话表，保证已登录会话仍有效）。
func (d *DB) UpdateUsername(oldName, newName string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.data.Users {
		if d.data.Users[i].Username == oldName {
			d.data.Users[i].Username = newName
		}
	}
	for i := range d.data.Sessions {
		if d.data.Sessions[i].Username == oldName {
			d.data.Sessions[i].Username = newName
		}
	}
	return d.save()
}

// ---------- 插件 ----------

// ListPlugins 返回全部已安装插件（按标题排序）。
func (d *DB) ListPlugins() ([]PluginRecord, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]PluginRecord, len(d.data.Plugins))
	copy(out, d.data.Plugins)
	// 简单排序：按标题
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].Title < out[j-1].Title; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out, nil
}

// GetPlugin 按名查询插件；第二个返回值为是否存在。
// （早期版本第三个返回值是永远为 nil 的 error，纯属误导，已去掉。）
func (d *DB) GetPlugin(name string) (PluginRecord, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, p := range d.data.Plugins {
		if p.Name == name {
			return p, true
		}
	}
	return PluginRecord{}, false
}

// UpsertPlugin 写入/更新插件记录（安装或升级时调用，keepalive 单独维护）。
func (d *DB) UpsertPlugin(p PluginRecord) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.data.Plugins {
		if d.data.Plugins[i].Name == p.Name {
			d.data.Plugins[i] = p
			return d.save()
		}
	}
	if p.InstalledAt == "" {
		p.InstalledAt = Now()
	}
	d.data.Plugins = append(d.data.Plugins, p)
	return d.save()
}

// DeletePlugin 删除插件记录（卸载时调用）。
func (d *DB) DeletePlugin(name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.data.Plugins {
		if d.data.Plugins[i].Name == name {
			d.data.Plugins = append(d.data.Plugins[:i], d.data.Plugins[i+1:]...)
			return d.save()
		}
	}
	return nil
}

// SetKeepalive 设置插件的「后台保活」标记。
func (d *DB) SetKeepalive(name string, v bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.data.Plugins {
		if d.data.Plugins[i].Name == name {
			d.data.Plugins[i].Keepalive = v
			return d.save()
		}
	}
	return nil
}

// IsInstalled 判断插件是否已安装（实现 plugins.Store 接口）。
func (d *DB) IsInstalled(name string) bool {
	_, ok := d.GetPlugin(name)
	return ok
}

// IsKeepalive 判断插件是否开启了后台保活（实现 plugins.Store 接口）。
func (d *DB) IsKeepalive(name string) bool {
	p, ok := d.GetPlugin(name)
	return ok && p.Keepalive
}

// ---------- 设置 ----------

// GetSetting 读取设置项；不存在时 ok=false。
func (d *DB) GetSetting(key string) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	v, ok := d.data.Settings[key]
	return v, ok
}

// SetSetting 写入/更新设置项（upsert）。
func (d *DB) SetSetting(key, value string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.data.Settings[key] = value
	return d.save()
}

// ---------- 会话 ----------

// maxSessions 会话表容量上限。超出时淘汰最旧的已失效记录，其次淘汰最旧记录。
// 面板是单管理员场景，正常不会接近这个数字；设上限只为防御「会话只增不减」无限膨胀
// （每次登录写一条，永不清理会让 panel.json 与内存都持续增长，鉴权还每次线性扫描）。
const maxSessions = 512

// pruneSessionsLocked 清理失效会话：先删已过期与已吊销，再按容量上限淘汰最旧记录。
// 调用方须持锁。
func (d *DB) pruneSessionsLocked(now time.Time) {
	if len(d.data.Sessions) == 0 {
		return
	}
	kept := d.data.Sessions[:0]
	for _, s := range d.data.Sessions {
		if s.Revoked {
			continue
		}
		if exp, err := time.Parse(time.RFC3339, s.ExpiresAt); err == nil && now.After(exp) {
			continue
		}
		kept = append(kept, s)
	}
	d.data.Sessions = kept
	if len(d.data.Sessions) <= maxSessions {
		return
	}
	// 仍超限：保留最新的 maxSessions 条（Sessions 按写入顺序追加）
	d.data.Sessions = append([]Session(nil), d.data.Sessions[len(d.data.Sessions)-maxSessions:]...)
}

// CreateSession 记录一个登录会话（写入前先修剪失效记录）。
func (d *DB) CreateSession(s Session) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pruneSessionsLocked(time.Now())
	ids := make([]int64, 0, len(d.data.Sessions))
	for _, s := range d.data.Sessions {
		ids = append(ids, s.ID)
	}
	s.ID = nextID(ids)
	if s.CreatedAt == "" {
		s.CreatedAt = Now()
	}
	d.data.Sessions = append(d.data.Sessions, s)
	return d.save()
}

// GetSessionByTokenHash 按令牌哈希查询会话（认证中间件用）。
func (d *DB) GetSessionByTokenHash(hash string) (Session, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, s := range d.data.Sessions {
		if s.TokenHash == hash {
			return s, true
		}
	}
	return Session{}, false
}

// ListSessions 返回某用户的全部会话（按创建时间倒序）。
func (d *DB) ListSessions(username string) ([]Session, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := []Session{}
	for _, s := range d.data.Sessions {
		if s.Username == username {
			out = append(out, s)
		}
	}
	// 倒序：新会话在前
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// RevokeSessionByJTI 按 jti 下线指定会话。
func (d *DB) RevokeSessionByJTI(jti string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.data.Sessions {
		if d.data.Sessions[i].JTI == jti {
			d.data.Sessions[i].Revoked = true
			return d.save()
		}
	}
	return nil
}

// RevokeSessionByTokenHash 按令牌 SHA-256 指纹吊销会话（logout 用：
// 无需校验签名，只要 cookie 值还在就能吊销对应服务端记录）。
func (d *DB) RevokeSessionByTokenHash(hash string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.data.Sessions {
		if d.data.Sessions[i].TokenHash == hash && !d.data.Sessions[i].Revoked {
			d.data.Sessions[i].Revoked = true
			return d.save()
		}
	}
	return nil
}

// RevokeOtherSessions 下线某用户除 keepJTI 外的所有会话（改密码后调用），返回下线数量。
func (d *DB) RevokeOtherSessions(username, keepJTI string) (int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := int64(0)
	for i := range d.data.Sessions {
		if d.data.Sessions[i].API {
			continue // API 会话（MCP Agent 等）不参与单会话互踢
		}
		if d.data.Sessions[i].Username == username &&
			d.data.Sessions[i].JTI != keepJTI && !d.data.Sessions[i].Revoked {
			d.data.Sessions[i].Revoked = true
			n++
		}
	}
	if n > 0 {
		return n, d.save()
	}
	return 0, nil
}

// RevokeOtherSessionsIncludingAPI 下线某用户除 keepJTI 外的全部会话（含 API 会话）。
//
// 与 RevokeOtherSessions 的区别：后者用于「单账号单会话」登录互踢，刻意放过
// MCP Agent 之类的 API 会话；本函数用于改密码与「下线其他全部会话」——在这两种
// 场景下 API 会话也必须失效，否则口令轮换/强制下线之后旧凭据仍然可用。
func (d *DB) RevokeOtherSessionsIncludingAPI(username, keepJTI string) (int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := int64(0)
	for i := range d.data.Sessions {
		if d.data.Sessions[i].Username == username &&
			d.data.Sessions[i].JTI != keepJTI && !d.data.Sessions[i].Revoked {
			d.data.Sessions[i].Revoked = true
			n++
		}
	}
	if n > 0 {
		return n, d.save()
	}
	return 0, nil
}

// RevokeAllSessions 下线某用户全部会话。
func (d *DB) RevokeAllSessions(username string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.data.Sessions {
		if d.data.Sessions[i].Username == username {
			d.data.Sessions[i].Revoked = true
		}
	}
	return d.save()
}
