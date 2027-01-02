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

import (
	"context"
	"fmt"
	"net/http"
	"strings"
)

type databaseEntry struct {
	Name   string `json:"name"`
	System bool   `json:"system"`
}

type tableEntry struct {
	Name string `json:"name"`
}

type columnEntry struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Null    string `json:"null"`
	Key     string `json:"key"`
	Default string `json:"default"`
	Extra   string `json:"extra"`
}

// schemaSQL 生成浏览用的 SQL。库名/表名在这里已经过了白名单校验，可以安全拼接。
func schemaSQL(db, table string) (string, error) {
	switch {
	case db == "" && table == "":
		return "SHOW DATABASES", nil
	case table == "":
		return "SHOW TABLES FROM " + db, nil
	case db == "":
		return "", fmt.Errorf("查表结构需要同时给库名")
	default:
		return "SHOW COLUMNS FROM " + table + " FROM " + db, nil
	}
}

func (s *server) handleSchema(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	db := strings.TrimSpace(q.Get("db"))
	table := strings.TrimSpace(q.Get("table"))
	if db != "" && !isIdent(db) {
		writeErr(w, http.StatusBadRequest, "库名只能用字母、数字、下划线、$")
		return
	}
	if table != "" && !isIdent(table) {
		writeErr(w, http.StatusBadRequest, "表名只能用字母、数字、下划线、$")
		return
	}
	c, err := s.lookupConnection(q.Get("conn"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if c.PasswordErr != "" {
		writeErr(w, http.StatusBadRequest, c.PasswordErr)
		return
	}
	stmt, err := schemaSQL(db, table)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	cols, rows, err := s.runSchemaSQL(r.Context(), c, stmt)
	if err != nil {
		// 用 502 而不是 200：浏览失败要让页面的统一错误处理弹出数据库的原话，
		// 而不是给一张空树让用户以为「这个库里什么都没有」。
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	resp := map[string]any{"conn": c.ID, "db": db, "table": table}
	switch {
	case db == "":
		list := make([]databaseEntry, 0, len(rows))
		for _, row := range rows {
			if len(row) == 0 {
				continue
			}
			list = append(list, databaseEntry{Name: row[0], System: isSystemDB(row[0])})
		}
		resp["databases"] = list
	case table == "":
		list := make([]tableEntry, 0, len(rows))
		for _, row := range rows {
			if len(row) == 0 {
				continue
			}
			list = append(list, tableEntry{Name: row[0]})
		}
		resp["tables"] = list
	default:
		list := make([]columnEntry, 0, len(rows))
		for _, row := range rows {
			list = append(list, columnEntry{
				Name:    fieldAt(cols, row, "Field"),
				Type:    fieldAt(cols, row, "Type"),
				Null:    fieldAt(cols, row, "Null"),
				Key:     fieldAt(cols, row, "Key"),
				Default: fieldAt(cols, row, "Default"),
				Extra:   fieldAt(cols, row, "Extra"),
			})
		}
		resp["columns"] = list
	}
	writeJSON(w, http.StatusOK, resp)
}

// runSchemaSQL 跑一条只读浏览语句（强制只读、强制带表头）。
func (s *server) runSchemaSQL(ctx context.Context, c Connection, sql string) ([]string, [][]string, error) {
	res, err := s.runMySQL(ctx, c, "", sql, schemaTimeout, true)
	if err != nil {
		return nil, nil, err
	}
	if res.ExitCode != 0 {
		return nil, nil, fmt.Errorf("%s", stderrTail(res, 1500))
	}
	cols, rows, _, _ := parseBatch(string(res.Stdout), true)
	return cols, rows, nil
}

// fieldAt 按列名取值；列名对不上时返回空串而不是错位。
func fieldAt(cols []string, row []string, name string) string {
	for i, c := range cols {
		if strings.EqualFold(c, name) && i < len(row) {
			return row[i]
		}
	}
	return ""
}

func isSystemDB(name string) bool {
	switch strings.ToLower(name) {
	case "information_schema", "mysql", "performance_schema", "sys":
		return true
	}
	return false
}
