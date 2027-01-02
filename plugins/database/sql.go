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
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	// maxQueryRows 一次性最多回多少行：面板是浏览器里的表格，几千行既看不过来也传不动
	maxQueryRows = 500
	// maxQueryOutputBytes stdout 上限：防止一条 SELECT * 把插件进程内存打爆
	maxQueryOutputBytes = 8 << 20
	// maxStatementBytes 单条 SQL 上限，避免把整个文件塞进 stdin
	maxStatementBytes = 1 << 20

	connTestTimeout = 5 * time.Second
	queryTimeout    = 60 * time.Second
	schemaTimeout   = 20 * time.Second

	// auditSQLPreview 审计里只记 SQL 前 80 个字符：够看出「做了什么」，
	// 又不会把 INSERT 的具体数据（手机号、邮箱）抄进日志。
	auditSQLPreview = 80

	modeRead  = "read"
	modeWrite = "write"

	levelRead        = "read"
	levelWrite       = "write"
	levelDestructive = "destructive"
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

// ---------- 命令行参数生成（与执行分离，便于单测与「命令预览」） ----------

// quoteOptionValue 把值写进 my.cnf 风格的引号里。
// 反斜杠与双引号必须转义：密码里一个 " 就能让凭据文件被解析成别的东西。
func quoteOptionValue(v string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return `"` + r.Replace(v) + `"`
}

// clientCommonArgs 是 mysql / mysqldump 共用的连接参数。
// --defaults-extra-file 必须排在第一个：客户端只在这个位置读取它。
//
// 注意这里**不放** --connect-timeout：MariaDB 的 mysqldump 不认这个 MySQL 专有参数，
// 带上会让整个备份直接失败（2026-12-06 在 174 的 MariaDB 10.11 上实测：
// "mysqldump: unknown variable 'connect-timeout=5'"）。超时只加给 mysql 客户端。
func clientCommonArgs(c Connection, credFile string) []string {
	args := []string{"--defaults-extra-file=" + credFile}
	if c.Charset != "" {
		args = append(args, "--default-character-set="+c.Charset)
	}
	return append(args, "-h", c.Host, "-P", strconv.Itoa(c.Port), "-u", c.User)
}

// connectTimeoutArgs 只给 mysql 客户端用（MySQL 与 MariaDB 的 mysql 客户端都支持）。
func connectTimeoutArgs() []string { return []string{"--connect-timeout=5"} }

// mysqlArgs 生成 mysql 客户端的参数。
//
// 一律 --batch --raw：批处理下 \t 分列、\n 分行，解析不用猜对齐；
// skipColumnNames=true 时连表头也不输出（内部探测用，表头没意义还多一行）。
func mysqlArgs(c Connection, credFile, db string, skipColumnNames bool) []string {
	args := append(clientCommonArgs(c, credFile), connectTimeoutArgs()...)
	args = append(args, "--batch", "--raw")
	if skipColumnNames {
		args = append(args, "--skip-column-names")
	}
	if db != "" {
		args = append(args, "-D", db)
	}
	return args
}

// clientBinary 找 mysql 客户端。Debian 的 mariadb-client 通常也提供 mysql 这个名字，两个都试。
func (s *server) clientBinary() (string, error) {
	for _, name := range []string{"mysql", "mariadb"} {
		if p, ok := s.run.LookPath(name); ok {
			return p, nil
		}
	}
	return "", fmt.Errorf("系统里找不到 mysql 客户端（Debian/Ubuntu: apt install default-mysql-client 或 mariadb-client）")
}

// withCredentials 生成一份临时凭据文件，回调结束后立即删除。
//
// 不用 -p<密码> 也不用 MYSQL_PWD：命令行参数会进 ps（同机任何用户可见），
// 环境变量会留在子进程环境里；临时文件 0600、目录 0700、用完即删，
// 只有同用户或 root 可能看到——这也是 mysql 官方推荐的传密码方式。
func (s *server) withCredentials(c Connection, fn func(credFile string) error) error {
	dir := filepath.Join(s.home, "etc", "database", ".tmp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建凭据临时目录失败: %w", err)
	}
	f, err := os.CreateTemp(dir, "cred-*.cnf") // CreateTemp 建出来就是 0600
	if err != nil {
		return fmt.Errorf("创建临时凭据文件失败: %w", err)
	}
	name := f.Name()
	defer os.Remove(name)
	content := "[client]\nuser=" + quoteOptionValue(c.User) + "\npassword=" + quoteOptionValue(c.Password) + "\n"
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		return fmt.Errorf("写入临时凭据文件失败: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("写入临时凭据文件失败: %w", err)
	}
	return fn(name)
}

// runMySQL 执行一条已确定下来的 SQL，返回原始结果。
//
// SQL 走 stdin 而不是 -e 参数：进程命令行里不留查询原文，
// 也不会遇到命令行长度上限。超时靠 context 兜底——卡住的查询必须能被取消。
func (s *server) runMySQL(ctx context.Context, c Connection, db, sql string, timeout time.Duration, withHeader bool) (execResult, error) {
	bin, err := s.clientBinary()
	if err != nil {
		return execResult{}, err
	}
	if len(sql) > maxStatementBytes {
		return execResult{}, fmt.Errorf("这条 SQL 太长（超过 %d KB）", maxStatementBytes>>10)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var res execResult
	err = s.withCredentials(c, func(cred string) error {
		r, err := s.run.Run(ctx, execRequest{
			Name:      bin,
			Args:      mysqlArgs(c, cred, db, !withHeader),
			Stdin:     strings.NewReader(strings.TrimRight(sql, "; \t\r\n") + ";\n"),
			MaxStdout: maxQueryOutputBytes,
		})
		res = r
		return err
	})
	return res, err
}

// parseBatch 解析 mysql --batch 的 TSV 输出（\t 分列、\n 分行）。
//
// withHeader=true 时第一行是列名——这是 mysql 批处理模式的固定行为，
// 页面的结果表要靠它才有表头。内部探测用 --skip-column-names，传 false。
func parseBatch(out string, withHeader bool) (columns []string, rows [][]string, truncated, mismatch bool) {
	out = strings.TrimSuffix(out, "\n")
	if strings.TrimSpace(out) == "" {
		return nil, nil, false, false
	}
	lines := strings.Split(out, "\n")
	idx := 0
	if withHeader {
		columns = strings.Split(strings.TrimSuffix(lines[0], "\r"), "\t")
		idx = 1
	}
	for ; idx < len(lines); idx++ {
		if len(rows) >= maxQueryRows {
			truncated = true
			break
		}
		fields := strings.Split(strings.TrimSuffix(lines[idx], "\r"), "\t")
		if len(columns) > 0 && len(fields) != len(columns) {
			// --raw 不转义字段内的制表符/换行，含这些字符的值会把一行拆歪。
			// 与其默默错位，不如给页面一个明确的告警。
			mismatch = true
		}
		rows = append(rows, fields)
	}
	return columns, rows, truncated, mismatch
}

// stderrTail 取命令输出的尾部作为错误文案（错误信息总在最后几行）。
func stderrTail(res execResult, max int) string {
	msg := strings.TrimSpace(string(res.Stderr))
	if msg == "" {
		msg = strings.TrimSpace(string(res.Stdout))
	}
	msg = strings.Join(strings.Fields(msg), " ")
	if msg == "" {
		return fmt.Sprintf("命令退出码 %d（没有输出）", res.ExitCode)
	}
	if r := []rune(msg); len(r) > max {
		msg = "…" + string(r[len(r)-max:])
	}
	return msg
}

// ---------- HTTP：查询 ----------

type queryRequest struct {
	Conn      string `json:"conn"`
	DB        string `json:"db"`
	SQL       string `json:"sql"`
	Mode      string `json:"mode"`
	ConfirmDB string `json:"confirm_db"`
}

func (s *server) handleQuery(w http.ResponseWriter, r *http.Request) {
	var req queryRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	c, err := s.lookupConnection(req.Conn)
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if c.PasswordErr != "" {
		writeErr(w, http.StatusBadRequest, c.PasswordErr)
		return
	}
	plan, err := analyzeSQL(req.SQL)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	targetDB := strings.TrimSpace(req.DB)
	if targetDB == "" {
		targetDB = c.Database
	}
	if targetDB != "" && !isIdent(targetDB) {
		writeErr(w, http.StatusBadRequest, "库名只能用字母、数字、下划线、$")
		return
	}
	level, err := authorizeQuery(plan, req.Mode, targetDB, strings.TrimSpace(req.ConfirmDB))
	if err != nil {
		s.audit(r, "db.query", levelWrite, targetLabel(c, targetDB), "failed", "拦截: "+err.Error()+" | sql="+sqlSnippet(req.SQL))
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	start := s.now()
	res, rawErr := s.runMySQL(r.Context(), c, targetDB, plan.Statement, queryTimeout, true)
	dur := s.now().Sub(start).Milliseconds()
	if rawErr != nil {
		s.audit(r, "db.query", level, targetLabel(c, targetDB), "failed", "sql="+sqlSnippet(req.SQL)+" | "+rawErr.Error())
		writeErr(w, http.StatusInternalServerError, rawErr.Error())
		return
	}
	if res.ExitCode != 0 {
		msg := stderrTail(res, 1500)
		s.audit(r, "db.query", level, targetLabel(c, targetDB), "failed", "sql="+sqlSnippet(req.SQL)+" | "+msg)
		// 200 + ok:false：SQL 报错是正常结果（写错了、表不存在），页面要原样显示数据库的原话
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "error": msg, "mode": level, "duration_ms": dur,
			"statement": plan.Statement,
		})
		return
	}
	columns, rows, truncated, mismatch := parseBatch(string(res.Stdout), true)
	if columns == nil {
		columns = []string{}
	}
	if rows == nil {
		rows = [][]string{}
	}
	warnings := []string{}
	if plan.More {
		warnings = append(warnings, "只执行了第一条语句，分号后面的内容已忽略")
	}
	if truncated {
		warnings = append(warnings, fmt.Sprintf("结果超过 %d 行，只返回前 %d 行；请加 LIMIT 或 WHERE 缩小范围", maxQueryRows, maxQueryRows))
	}
	if res.Truncated {
		warnings = append(warnings, fmt.Sprintf("结果输出超过 %d MB 上限，后面的内容已丢弃；请加 LIMIT 或 WHERE 缩小范围", maxQueryOutputBytes>>20))
	}
	if mismatch {
		warnings = append(warnings, "有字段里带了制表符或换行，行与列可能对不齐（--raw 模式不转义）")
	}
	// affected 对写操作只能是「未知」：mysql 客户端在批处理模式下不回传影响行数，
	// 编一个数字比留空更容易误导人。
	affected, affectedKnown := 0, true
	if level != levelRead {
		affected, affectedKnown = -1, false
	}
	s.audit(r, "db.query", level, targetLabel(c, targetDB), "ok",
		fmt.Sprintf("sql=%s | rows=%d | %dms", sqlSnippet(req.SQL), len(rows), dur))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"mode":           level,
		"statement":      plan.Statement,
		"columns":        columns,
		"rows":           rows,
		"row_count":      len(rows),
		"affected":       affected,
		"affected_known": affectedKnown,
		"duration_ms":    dur,
		"truncated":      truncated || res.Truncated,
		"warnings":       warnings,
	})
}

// ---------- HTTP：库/表浏览 ----------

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
