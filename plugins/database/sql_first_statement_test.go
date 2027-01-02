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
	"strings"
	"testing"
)

// TestFirstStatement 锁定 firstStatement 的现有行为：
// 分号只在引号/注释之外才算语句分隔符；返回第一条语句和「后面是否还有内容」。
func TestFirstStatement(t *testing.T) {
	tests := []struct {
		name string
		sql  string
		want string
		more bool
	}{
		{name: "空输入", sql: "", want: "", more: false},
		{name: "没有分号", sql: "SELECT 1", want: "SELECT 1", more: false},
		{name: "末尾分号", sql: "SELECT 1;", want: "SELECT 1", more: false},
		{name: "两条语句", sql: "SELECT 1; SELECT 2", want: "SELECT 1", more: true},
		{name: "开头分号", sql: "; SELECT 1", want: "", more: true},
		{name: "分号后只有空白", sql: "SELECT 1;   ", want: "SELECT 1", more: false},
		{name: "分号后行注释", sql: "SELECT 1; -- nothing", want: "SELECT 1", more: false},
		{name: "分号后块注释", sql: "SELECT 1; /* nothing */", want: "SELECT 1", more: false},
		{name: "分号后井号注释", sql: "SELECT 1; # nothing", want: "SELECT 1", more: false},
		{name: "单引号内的分号", sql: "SELECT 'a;b' AS x; SELECT 2", want: "SELECT 'a;b' AS x", more: true},
		{name: "双引号内的分号", sql: `SELECT "a;b" AS x; SELECT 2`, want: `SELECT "a;b" AS x`, more: true},
		{name: "反引号内的分号", sql: "SELECT `a;b` FROM t; SELECT 2", want: "SELECT `a;b` FROM t", more: true},
		{name: "单引号双写", sql: "SELECT 'it''s;ok'; SELECT 2", want: "SELECT 'it''s;ok'", more: true},
		{name: "单引号反斜杠转义", sql: `SELECT 'it\'s;ok'; SELECT 2`, want: `SELECT 'it\'s;ok'`, more: true},
		{name: "双引号双写", sql: `SELECT "a""b;c"; SELECT 2`, want: `SELECT "a""b;c"`, more: true},
		{name: "双引号反斜杠转义", sql: `SELECT "a\"b;c"; SELECT 2`, want: `SELECT "a\"b;c"`, more: true},
		{name: "反引号双写", sql: "SELECT `a``b;c` FROM t; SELECT 2", want: "SELECT `a``b;c` FROM t", more: true},
		{name: "井号注释吞掉分号", sql: "SELECT 1 # ; not a statement\n; SELECT 2", want: "SELECT 1 # ; not a statement\n", more: true},
		{name: "短横线注释吞掉分号", sql: "SELECT 1 -- ; not a statement\n; SELECT 2", want: "SELECT 1 -- ; not a statement\n", more: true},
		{name: "短横线后无空白是减号", sql: "SELECT 1--1; SELECT 2", want: "SELECT 1--1", more: true},
		{name: "短横线注释后跟制表符", sql: "SELECT 1 --\t; not a statement\n; SELECT 2", want: "SELECT 1 --\t; not a statement\n", more: true},
		{name: "块注释吞掉分号", sql: "SELECT 1 /* ; not a statement */; SELECT 2", want: "SELECT 1 /* ; not a statement */", more: true},
		{name: "块注释在分号前", sql: "SELECT /* ; */ 1; SELECT 2", want: "SELECT /* ; */ 1", more: true},
		{name: "未闭合块注释", sql: "SELECT 1 /* ; SELECT 2", want: "SELECT 1 /* ; SELECT 2", more: false},
		{name: "未闭合单引号", sql: "SELECT 'a;b", want: "SELECT 'a;b", more: false},
		{name: "未闭合双引号", sql: `SELECT "a;b`, want: `SELECT "a;b`, more: false},
		{name: "未闭合反引号", sql: "SELECT `a;b", want: "SELECT `a;b", more: false},
		{name: "开头行注释", sql: "-- c\n; SELECT 2", want: "-- c\n", more: true},
		{name: "只有注释和分号", sql: "-- c\n;", want: "-- c\n", more: false},
		{name: "连续分号", sql: "SELECT 1;; SELECT 2", want: "SELECT 1", more: true},
		{name: "转义到结尾的单引号", sql: `SELECT 'a\'`, want: `SELECT 'a\'`, more: false},
		{name: "引号外的反斜杠", sql: `SELECT 1\`, want: `SELECT 1\`, more: false},
		{name: "行尾井号注释", sql: "SELECT 1 # ;", want: "SELECT 1 # ;", more: false},
		{name: "行尾短横线注释", sql: "SELECT 1 --", want: "SELECT 1 --", more: false},
		{name: "带空格的减号", sql: "SELECT 1 - -2; SELECT 2", want: "SELECT 1 - -2", more: true},
		{name: "短横线后无空白不吞分号", sql: "SELECT 1 --; comment\n; SELECT 2", want: "SELECT 1 --", more: true},
		{name: "双引号内的单引号", sql: `SELECT "a'b;c"; SELECT 2`, want: `SELECT "a'b;c"`, more: true},
		{name: "单引号内的双引号", sql: `SELECT 'a"b;c'; SELECT 2`, want: `SELECT 'a"b;c'`, more: true},
		{name: "引号内的短横线注释", sql: "SELECT '-- ;' AS x; SELECT 2", want: "SELECT '-- ;' AS x", more: true},
		{name: "引号内的块注释", sql: "SELECT '/* ; */' AS x; SELECT 2", want: "SELECT '/* ; */' AS x", more: true},
		{name: "反引号内的反斜杠", sql: "SELECT `a\\`; SELECT 2", want: "SELECT `a\\`", more: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, more := firstStatement(tt.sql)
			if got != tt.want || more != tt.more {
				t.Fatalf("firstStatement(%q) = (%q, %v)，期望 (%q, %v)", tt.sql, got, more, tt.want, tt.more)
			}
		})
	}
}

// FuzzFirstStatement 用不变量约束切分结果：返回的语句必须是输入前缀；
// 一旦提前切分，切点必须是分号，且 more 必须与分号后的实际内容一致。
func FuzzFirstStatement(f *testing.F) {
	for _, seed := range []string{
		"",
		"SELECT 1",
		"SELECT 'a;b'; SELECT 2",
		"SELECT 1 /* ; */; SELECT 2",
		"-- c\n; SELECT 2",
		"SELECT `a;b`; SELECT 2",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, sql string) {
		stmt, more := firstStatement(sql)
		if !strings.HasPrefix(sql, stmt) {
			t.Fatalf("firstStatement(%q) = %q，不是输入前缀", sql, stmt)
		}
		if len(stmt) < len(sql) {
			if sql[len(stmt)] != ';' {
				t.Fatalf("firstStatement(%q) = %q，切点不是分号", sql, stmt)
			}
			if got := hasSQLContent(sql[len(stmt)+1:]); got != more {
				t.Fatalf("firstStatement(%q) = (%q, %v)，分号后实际有内容=%v", sql, stmt, more, got)
			}
		} else if more {
			t.Fatalf("firstStatement(%q) 返回 more=true 但没有切分", sql)
		}
	})
}
