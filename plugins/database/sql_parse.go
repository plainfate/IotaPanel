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
	"fmt"
	"regexp"
	"strings"
)

// identRe 是库名/表名的白名单字符集（设计稿 §3.4）。
var identRe = regexp.MustCompile(`^[A-Za-z0-9_$]+$`)

// isIdent 校验库名/表名。
//
// 这些名字会直接拼进 SQL 文本（SHOW TABLES FROM <db>），不是命令行参数，
// 所以只能白名单字符集：反引号转义一旦漏一个分支就是注入面。
func isIdent(s string) bool {
	return s != "" && len(s) <= 64 && identRe.MatchString(s)
}

var (
	// readOnlyKeywords 是只读白名单：默认模式下只有这五个能过。
	readOnlyKeywords = map[string]bool{
		"SELECT": true, "SHOW": true, "DESC": true, "DESCRIBE": true, "EXPLAIN": true,
	}
	// destructiveKeywords 是「写了就难回头」的语句：写模式之外还要输入目标库名。
	// 设计稿点名的五个之外，RENAME/GRANT/REVOKE 同为不可逆的破坏性操作，一并要求确认。
	destructiveKeywords = map[string]bool{
		"DROP": true, "TRUNCATE": true, "DELETE": true, "UPDATE": true, "ALTER": true,
		"RENAME": true, "GRANT": true, "REVOKE": true,
	}
)

// sqlPlan 是一条用户 SQL 的分析结果。
type sqlPlan struct {
	Statement   string // 只含第一条语句（分号之后的内容不会被执行）
	Keyword     string // 首关键字（大写）
	ReadOnly    bool
	Destructive bool
	More        bool   // 输入里是否还有被忽略的其它语句
	Reason      string // 首关键字看着像只读、实际会写东西时，这里给出人话原因
}

// analyzeSQL 解析用户输入：切出第一条语句、判定首关键字。
func analyzeSQL(sql string) (sqlPlan, error) {
	if strings.TrimSpace(sql) == "" {
		return sqlPlan{}, fmt.Errorf("SQL 不能为空")
	}
	stmt, more := firstStatement(sql)
	cleaned := strings.TrimSpace(stripLeadingComments(stmt))
	for strings.HasSuffix(cleaned, ";") {
		cleaned = strings.TrimSpace(strings.TrimSuffix(cleaned, ";"))
	}
	if cleaned == "" {
		return sqlPlan{}, fmt.Errorf("这条语句是空的（只有注释或分号）")
	}
	kw := leadingKeyword(cleaned)
	plan := sqlPlan{
		Statement:   cleaned,
		Keyword:     kw,
		ReadOnly:    readOnlyKeywords[kw],
		Destructive: destructiveKeywords[kw],
		More:        more,
	}
	if plan.ReadOnly {
		// 首关键字白名单有两个已知旁路：它们的第一个词是 SELECT/EXPLAIN，
		// 但真的会写东西。这里把它们踢出只读，改成「需要写模式」。
		if reason, ok := readModeBypass(cleaned, kw); ok {
			plan.ReadOnly = false
			plan.Reason = reason
		}
	}
	return plan, nil
}

// readModeBypass 识别「首关键字合法但会写」的语句。
//
// 注意这只是尽力而为：真正的边界是数据库账号的权限（最小权限账号），
// 文本判断永远可能被绕开（比如把关键字拆进注释或字符串里）。
func readModeBypass(cleaned, kw string) (string, bool) {
	switch kw {
	case "EXPLAIN":
		// MySQL 8 的 EXPLAIN ANALYZE 会真的执行语句（不是只看计划）
		if secondWord(cleaned) == "ANALYZE" {
			return "EXPLAIN ANALYZE 会真的执行这条语句（MySQL 8），不算只读", true
		}
	case "SELECT":
		upper := strings.ToUpper(cleaned)
		if strings.Contains(upper, "INTO OUTFILE") || strings.Contains(upper, "INTO DUMPFILE") {
			return "SELECT ... INTO OUTFILE 会往数据库服务器上写文件", true
		}
	}
	return "", false
}

// secondWord 返回首关键字之后的下一个单词（大写）。
func secondWord(s string) string {
	i := 0
	for i < len(s) && !isAlphaByte(s[i]) && s[i] != '_' {
		i++
	}
	for i < len(s) && (isAlphaByte(s[i]) || s[i] == '_') {
		i++
	}
	for i < len(s) && isSpaceByte(s[i]) {
		i++
	}
	start := i
	for i < len(s) && (isAlphaByte(s[i]) || s[i] == '_') {
		i++
	}
	return strings.ToUpper(s[start:i])
}

// authorizeQuery 判定这次执行是否允许，返回最终的操作级别。
//
// 这里返回的级别直接决定审计记录的 level：read 只是看一眼，
// write 改了数据，destructive 属于「输入库名才能继续」的那一类。
func authorizeQuery(p sqlPlan, mode, targetDB, confirmDB string) (string, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		// 不传 mode = 只读。默认值是安全边界的一部分，不能靠前端「记得传」。
		mode = modeRead
	}
	switch mode {
	case modeRead:
		if !p.ReadOnly {
			if p.Reason != "" {
				return "", fmt.Errorf("当前是只读模式：%s。确认要这么做请先切到写模式（会记审计）", p.Reason)
			}
			kw := p.Keyword
			if kw == "" {
				kw = "这条语句"
			}
			return "", fmt.Errorf("当前是只读模式：只允许 SELECT / SHOW / DESC / DESCRIBE / EXPLAIN；%s 需要先显式切到写模式", kw)
		}
		return levelRead, nil
	case modeWrite:
		if p.Destructive {
			if targetDB == "" {
				return "", fmt.Errorf("%s 是破坏性语句：请先在左侧选中一个库，再输入库名确认", p.Keyword)
			}
			if confirmDB != targetDB {
				return "", fmt.Errorf("%s 是破坏性语句：请在确认框里输入目标库名「%s」再执行", p.Keyword, targetDB)
			}
			return levelDestructive, nil
		}
		return levelWrite, nil
	}
	return "", fmt.Errorf("mode 只能是 read 或 write")
}

// firstStatement 切出第一条语句，并告诉调用方后面还有没有内容。
//
// 只把第一条语句喂给 mysql 的 stdin，是「只执行第一条」最硬的保证：
// 分号后面的内容根本没有进入子进程，不存在「解析器看漏了」这种可能。
func firstStatement(sql string) (string, bool) {
	for i := 0; i < len(sql); i++ {
		switch sql[i] {
		case '\'':
			i = scanQuoted(sql, i+1, '\'', true)
		case '"':
			i = scanQuoted(sql, i+1, '"', true)
		case '`':
			i = scanQuoted(sql, i+1, '`', false)
		case '#':
			i = skipLineComment(sql, i)
		case '-':
			// MySQL 的 -- 注释要求后面跟空白，否则是减号（SELECT 1--1 合法）
			if isDashComment(sql, i) {
				i = skipLineComment(sql, i)
			}
		case '/':
			if i+1 < len(sql) && sql[i+1] == '*' {
				end, closed := skipBlockComment(sql, i)
				if !closed {
					// 注释没闭合：整段当一条，后面自然由关键字判定拦住
					return sql, false
				}
				i = end
			}
		case ';':
			return sql[:i], hasSQLContent(sql[i+1:])
		}
	}
	return sql, false
}

// scanQuoted 从引号内部（start）开始扫描，返回闭合引号的下标；未闭合返回 len(s)。
// backslash 为 true 时支持反斜杠转义（单/双引号），否则只支持双写转义（反引号）。
func scanQuoted(s string, start int, quote byte, backslash bool) int {
	for i := start; i < len(s); i++ {
		if backslash && s[i] == '\\' {
			i++
			continue
		}
		if s[i] != quote {
			continue
		}
		if i+1 < len(s) && s[i+1] == quote {
			i++
			continue
		}
		return i
	}
	return len(s)
}

// skipLineComment 从行注释起点 i 开始，返回换行符下标；没有换行返回 len(s)。
func skipLineComment(s string, i int) int {
	if j := strings.IndexByte(s[i:], '\n'); j >= 0 {
		return i + j
	}
	return len(s)
}

// isDashComment 判断 i 处的 -- 是否是 MySQL 行注释：-- 后必须跟空白或行尾。
func isDashComment(s string, i int) bool {
	return i+1 < len(s) && s[i+1] == '-' && (i+2 >= len(s) || isSpaceByte(s[i+2]))
}

// skipBlockComment 从 /* 的起点 i 开始，返回闭合 */ 中 / 的下标；未闭合返回 false。
func skipBlockComment(s string, i int) (int, bool) {
	j := strings.Index(s[i+2:], "*/")
	if j < 0 {
		return 0, false
	}
	return i + 2 + j + 1, true
}

func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

// stripLeadingComments 去掉语句开头的空白与注释，用于取首关键字。
//
// /*! ... */ 这种版本注释在 MySQL 里是可执行代码，同样当注释跳过：
// 跳过之后语句变空 → 被判成「空语句」拒绝，不会有人指望它被执行。
func stripLeadingComments(s string) string {
	for {
		s = strings.TrimLeft(s, " \t\r\n\v\f")
		switch {
		case strings.HasPrefix(s, "--") && (len(s) == 2 || isSpaceByte(s[2])):
			s = dropLine(s)
		case strings.HasPrefix(s, "#"):
			s = dropLine(s)
		case strings.HasPrefix(s, "/*"):
			j := strings.Index(s[2:], "*/")
			if j < 0 {
				return ""
			}
			s = s[2+j+2:]
		default:
			return s
		}
	}
}

func dropLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return ""
}

// hasSQLContent 判断一段文本去掉注释后还有没有内容。
func hasSQLContent(s string) bool {
	return strings.TrimSpace(stripLeadingComments(s)) != ""
}

// leadingKeyword 取首关键字（大写）。
//
// 开头允许有括号与空白：`(SELECT 1) UNION (SELECT 2)` 的首关键字仍然是 SELECT，
// 而 `(DROP ...)` 也会被正确认成 DROP（括号不是保护伞）。
func leadingKeyword(s string) string {
	i := 0
	for i < len(s) && (s[i] == '(' || isSpaceByte(s[i])) {
		i++
	}
	start := i
	for i < len(s) && (isAlphaByte(s[i]) || s[i] == '_') {
		i++
	}
	return strings.ToUpper(s[start:i])
}

func isAlphaByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// sqlSnippet 给审计用的 SQL 摘要。
func sqlSnippet(sql string) string {
	return clipRunes(strings.Join(strings.Fields(sql), " "), auditSQLPreview)
}

func targetLabel(c Connection, db string) string {
	if db == "" {
		return "conn=" + c.Name
	}
	return fmt.Sprintf("conn=%s db=%s", c.Name, db)
}
