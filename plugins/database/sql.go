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
