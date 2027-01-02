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

// database 插件：MySQL / MariaDB 的安装启停、连接管理、查询、备份恢复。
//
// 设计取舍：
//   - 不引 go-sql-driver/mysql，统一走 mysql / mysqldump 命令行：
//     少一个依赖树就少一片 CVE 面，也省掉「数据库驱动版本与面板耦合」的问题；
//   - 密码用 AES-256-GCM 加密落盘（密钥来自面板 JWT_SECRET），页面永不回显；
//   - 查询默认只读，写模式必须显式切换，破坏性语句还要输入目标库名；
//   - 所有系统命令都经过 runner 接口，测试里换成假实现——
//     开发机（Windows）上没有 mysql/apt/systemctl，真跑只会在真实服务器上造成破坏。
package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

func (s *server) handleListConnections(w http.ResponseWriter, r *http.Request) {
	cfg := s.readConfig()
	out := make([]connectionView, 0, len(cfg.Connections))
	for _, c := range cfg.Connections {
		out = append(out, c.view())
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"connections":          out,
		"system_enabled":       cfg.SystemEnabled,
		"notice_seen":          cfg.NoticeSeen,
		"jwt_secret_available": panelJWTSecret(s.home) != "",
	})
}

func (s *server) handleCreateConnection(w http.ResponseWriter, r *http.Request) {
	var in connectionInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	c, err := validateConnection(in)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if c.Password != "" {
		enc, err := encryptPassword(panelJWTSecret(s.home), c.Password)
		if err != nil {
			// 缺 JWT_SECRET 时拒绝保存：宁可不让存，也不能把明文写盘
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		c.enc = enc
		c.PasswordSet = true
	}
	c.ID = newConnID()
	err = s.mutateConfig(func(cfg *Config) error {
		for _, ex := range cfg.Connections {
			if strings.EqualFold(ex.Name, c.Name) {
				return fmt.Errorf("已经有同名连接「%s」了，换个名字", c.Name)
			}
		}
		cfg.Connections = append(cfg.Connections, c)
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "conn.add", "write", c.Name, "ok", fmt.Sprintf("id=%s host=%s:%d user=%s", c.ID, c.Host, c.Port, c.User))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "connection": c.view()})
}

func (s *server) handleUpdateConnection(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in connectionInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	c, err := validateConnection(in)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	c.ID = id
	var updated Connection
	err = s.mutateConfig(func(cfg *Config) error {
		for i := range cfg.Connections {
			if cfg.Connections[i].ID != id {
				continue
			}
			// 空密码 = 保持原值（页面不回显密码，只让用户选择「重设」）
			if c.Password == "" {
				c.Password = cfg.Connections[i].Password
				c.enc = cfg.Connections[i].enc
				c.PasswordSet = cfg.Connections[i].PasswordSet
			} else {
				enc, err := encryptPassword(panelJWTSecret(s.home), c.Password)
				if err != nil {
					return err
				}
				c.enc = enc
				c.PasswordSet = true
			}
			for j, other := range cfg.Connections {
				if j != i && strings.EqualFold(other.Name, c.Name) {
					return fmt.Errorf("已经有同名连接「%s」了，换个名字", c.Name)
				}
			}
			cfg.Connections[i] = c
			updated = c
			return nil
		}
		return fmt.Errorf("找不到这条连接")
	})
	if err != nil {
		code := http.StatusBadRequest
		if strings.Contains(err.Error(), "找不到") {
			code = http.StatusNotFound
		}
		writeErr(w, code, err.Error())
		return
	}
	s.audit(r, "conn.update", "write", updated.Name, "ok", "id="+updated.ID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "connection": updated.view()})
}

func (s *server) handleDeleteConnection(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var removed string
	err := s.mutateConfig(func(cfg *Config) error {
		for i := range cfg.Connections {
			if cfg.Connections[i].ID != id {
				continue
			}
			removed = cfg.Connections[i].Name
			cfg.Connections = append(cfg.Connections[:i], cfg.Connections[i+1:]...)
			return nil
		}
		return fmt.Errorf("找不到这条连接")
	})
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	s.audit(r, "conn.delete", "write", removed, "ok", "id="+id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleTestConnection 用 SELECT 1 验证连通性，5 秒超时。
//
// 失败也返回 200 + ok:false：认证失败是最常见的正常结果（密码写错、端口不对），
// 页面需要拿到具体错误文案告诉用户下一步怎么改，而不是弹一个「HTTP 500」。
func (s *server) handleTestConnection(w http.ResponseWriter, r *http.Request) {
	c, err := s.lookupConnection(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if c.PasswordErr != "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": c.PasswordErr})
		return
	}
	start := s.now()
	res, rawErr := s.runMySQL(r.Context(), c, "", "SELECT 1", connTestTimeout, true)
	dur := s.now().Sub(start).Milliseconds()
	if rawErr != nil {
		s.audit(r, "conn.test", "read", c.Name, "failed", rawErr.Error())
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": rawErr.Error(), "duration_ms": dur})
		return
	}
	if res.ExitCode != 0 {
		msg := stderrTail(res, 800)
		s.audit(r, "conn.test", "read", c.Name, "failed", msg)
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": msg, "duration_ms": dur})
		return
	}
	s.audit(r, "conn.test", "read", c.Name, "ok", fmt.Sprintf("%dms", dur))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "duration_ms": dur, "result": strings.TrimSpace(string(res.Stdout))})
}
