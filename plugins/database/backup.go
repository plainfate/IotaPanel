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
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	// maxBackupBytes 单个备份文件上限 2GB（设计稿 §3.4）。
	// 超过就中止：磁盘写满的后果比「备份没做成」严重得多。
	maxBackupBytes = int64(2) << 30
	dumpTimeout    = 2 * time.Hour
	restoreTimeout = 2 * time.Hour

	backupDirName    = "backups"
	backupSuffix     = ".sql.gz"
	backupTimeLayout = "20060102-150405"
)

var (
	// backupNameRe 是备份文件名白名单：<库名>-<时间戳>.sql.gz
	backupNameRe = regexp.MustCompile(`^[A-Za-z0-9_$][A-Za-z0-9_$.-]*\.sql\.gz$`)

	errBackupTooLarge = fmt.Errorf("备份文件超过 %d GB 上限，已中止（这么大的库建议用命令行 mysqldump 手工导出）", maxBackupBytes>>30)
	errBadBackupName  = fmt.Errorf("备份文件名不合法（只允许本插件生成的 <库名>-<时间>.sql.gz）")
)

// validBackupName 校验备份文件名。
//
// file 参数来自 URL，是插件里唯一能让用户间接决定「读哪个文件」的入口，
// 所以三层都要拦：正则白名单、必须是纯文件名（不含目录分隔符）、显式拒绝 ..
func validBackupName(name string) bool {
	if name == "" || len(name) > 200 {
		return false
	}
	if strings.Contains(name, "..") {
		return false
	}
	if strings.ContainsAny(name, `/\`) {
		return false
	}
	if name != filepath.Base(name) {
		return false
	}
	return backupNameRe.MatchString(name)
}

// backupFileName 生成 <库名>-<时间戳>.sql.gz。
// 库名已经过 isIdent 白名单，所以文件名里不会出现需要转义的字符。
func backupFileName(db string, t time.Time) string {
	return db + "-" + t.Format(backupTimeLayout) + backupSuffix
}

// planDump 生成 mysqldump 命令（不执行，便于单测与命令预览）。
//
//   - --single-transaction：InnoDB 下拿一致性快照而不锁表，线上库也能导；
//   - --routines --triggers：存储过程/触发器不在表数据里，不加就会静默丢；
//   - --no-tablespaces：没有 PROCESS 权限的账号（面板常见配置）也能导；
//   - --hex-blob：二进制列按十六进制导出，恢复时不会被字符集转换弄坏。
func planDump(c Connection, db, credFile string) execRequest {
	args := append(clientCommonArgs(c, credFile),
		"--single-transaction", "--routines", "--triggers",
		"--no-tablespaces", "--hex-blob", "--quick", db)
	return execRequest{Name: "mysqldump", Args: args}
}

// planRestore 生成恢复用的 mysql 命令。
// gzip 解压在插件进程里做（gzip.Reader → stdin），所以这里不需要 shell 管道。
func planRestore(c Connection, db, credFile string) execRequest {
	args := append(clientCommonArgs(c, credFile), connectTimeoutArgs()...)
	args = append(args, "--batch", "--binary-mode")
	if db != "" {
		args = append(args, "-D", db)
	}
	return execRequest{Name: "mysql", Args: args}
}

func (s *server) backupDir() string {
	return filepath.Join(s.home, backupDirName)
}

// limitingWriter 在不超限的前提下转发写入，超限直接报错中止。
type limitingWriter struct {
	w     io.Writer
	n     int64
	limit int64
}

func (l *limitingWriter) Write(p []byte) (int, error) {
	if l.limit > 0 && l.n+int64(len(p)) > l.limit {
		return 0, errBackupTooLarge
	}
	n, err := l.w.Write(p)
	l.n += int64(n)
	return n, err
}

// runBackup 把 db 导出成 <PANEL_HOME>/backups/<db>-<时间>.sql.gz，返回文件名与最终大小。
//
// 先写 .part 再 rename：中途失败/被杀掉时，备份列表里不会出现一个「看着像备份、
// 其实是半截」的 gz 文件——恢复半截备份比没有备份更危险。
func (s *server) runBackup(ctx context.Context, c Connection, db string) (string, int64, error) {
	if !isIdent(db) {
		return "", 0, fmt.Errorf("库名只能用字母、数字、下划线、$")
	}
	dir := s.backupDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, fmt.Errorf("创建备份目录失败: %w", err)
	}
	name := backupFileName(db, s.now())
	finalPath := filepath.Join(dir, name)
	tmpPath := finalPath + ".part"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", 0, fmt.Errorf("创建备份文件失败: %w", err)
	}
	size, err := s.dumpInto(ctx, c, db, f)
	closeErr := f.Close()
	if err != nil {
		_ = os.Remove(tmpPath)
		return "", 0, err
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return "", 0, fmt.Errorf("写入备份文件失败: %w", closeErr)
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", 0, fmt.Errorf("保存备份文件失败: %w", err)
	}
	return name, size, nil
}

// dumpInto 把 mysqldump 的输出边 gzip 边写进 out，返回写入的字节数（压缩后）。
func (s *server) dumpInto(ctx context.Context, c Connection, db string, out io.Writer) (int64, error) {
	bin, ok := s.run.LookPath("mysqldump")
	if !ok {
		return 0, fmt.Errorf("系统里找不到 mysqldump（Debian/Ubuntu: apt install default-mysql-client 或 mariadb-client）")
	}
	lim := &limitingWriter{w: out, limit: maxBackupBytes}
	gz := gzip.NewWriter(lim)
	err := s.withCredentials(c, func(cred string) error {
		cctx, cancel := context.WithTimeout(ctx, dumpTimeout)
		defer cancel()
		req := planDump(c, db, cred)
		req.Name = bin
		res, err := s.run.Stream(cctx, req, gz)
		if err != nil {
			gz.Close()
			if errors.Is(err, errBackupTooLarge) {
				return errBackupTooLarge
			}
			return fmt.Errorf("执行 mysqldump 失败: %w", err)
		}
		if res.ExitCode != 0 {
			gz.Close()
			return fmt.Errorf("mysqldump 失败（退出码 %d）：%s", res.ExitCode, stderrTail(res, 1200))
		}
		return gz.Close()
	})
	if err != nil {
		return 0, err
	}
	return lim.n, nil
}

// runRestore 把备份文件恢复进 db。调用方负责先做一次自动备份。
func (s *server) runRestore(ctx context.Context, c Connection, db, file string) error {
	if !validBackupName(file) {
		return errBadBackupName
	}
	if !isIdent(db) {
		return fmt.Errorf("库名只能用字母、数字、下划线、$")
	}
	p := filepath.Join(s.backupDir(), file)
	f, err := os.Open(p)
	if err != nil {
		return fmt.Errorf("打开备份文件失败: %w", err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("这个备份文件不是合法的 gzip（可能只下了一半，或不是本插件生成的）: %w", err)
	}
	defer gz.Close()
	bin, ok := s.run.LookPath("mysql")
	if !ok {
		bin, ok = s.run.LookPath("mariadb")
	}
	if !ok {
		return fmt.Errorf("系统里找不到 mysql 客户端（Debian/Ubuntu: apt install default-mysql-client 或 mariadb-client）")
	}
	return s.withCredentials(c, func(cred string) error {
		cctx, cancel := context.WithTimeout(ctx, restoreTimeout)
		defer cancel()
		req := planRestore(c, db, cred)
		req.Name = bin
		req.Stdin = gz
		req.MaxStdout = 64 << 10
		res, err := s.run.Run(cctx, req)
		if err != nil {
			return fmt.Errorf("执行 mysql 失败: %w", err)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("恢复失败（退出码 %d）：%s", res.ExitCode, stderrTail(res, 1200))
		}
		return nil
	})
}

// backupEntry 是备份列表里的一项。
type backupEntry struct {
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	DB      string `json:"db"`
	ModTime string `json:"mtime"`
}

// listBackups 列出备份目录里的 .sql.gz（按时间倒序）。
func (s *server) listBackups() []backupEntry {
	out := []backupEntry{}
	entries, err := os.ReadDir(s.backupDir())
	if err != nil {
		return out
	}
	for _, e := range entries {
		if e.IsDir() || !validBackupName(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, backupEntry{
			Name:    e.Name(),
			Size:    info.Size(),
			DB:      backupDBName(e.Name()),
			ModTime: info.ModTime().Format("2006-01-02 15:04"),
		})
	}
	// 文件名里带 yyyyMMdd-HHmmss，倒序排就是最近的在前
	sort.Slice(out, func(i, j int) bool { return out[i].Name > out[j].Name })
	return out
}

// backupDBName 从文件名反推库名（只用于展示）。
var backupStampRe = regexp.MustCompile(`^(.*)-[0-9]{8}-[0-9]{6}$`)

func backupDBName(name string) string {
	base := strings.TrimSuffix(name, backupSuffix)
	if m := backupStampRe.FindStringSubmatch(base); m != nil {
		return m[1]
	}
	return base
}

// ---------- HTTP ----------

func (s *server) handleBackup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Conn string `json:"conn"`
		DB   string `json:"db"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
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
	db := strings.TrimSpace(req.DB)
	if db == "" {
		db = c.Database
	}
	if !isIdent(db) {
		writeErr(w, http.StatusBadRequest, "请先选择要备份的库（库名只能用字母、数字、下划线、$）")
		return
	}
	start := s.now()
	name, size, err := s.runBackup(r.Context(), c, db)
	dur := s.now().Sub(start).Milliseconds()
	if err != nil {
		s.audit(r, "db.backup", levelWrite, targetLabel(c, db), "failed", err.Error())
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "db.backup", levelWrite, targetLabel(c, db), "ok", fmt.Sprintf("file=%s size=%d %dms", name, size, dur))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "file": name, "size": size, "duration_ms": dur, "dir": s.backupDir(),
	})
}

func (s *server) handleBackups(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"backups": s.listBackups(), "dir": s.backupDir()})
}

func (s *server) handleDownload(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !validBackupName(name) {
		writeErr(w, http.StatusBadRequest, errBadBackupName.Error())
		return
	}
	dir, err := filepath.Abs(s.backupDir())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "备份目录不可用")
		return
	}
	full, err := filepath.Abs(filepath.Join(dir, name))
	if err != nil || !strings.HasPrefix(full, dir+string(filepath.Separator)) {
		// 即使文件名过了白名单，也再确认一次落点仍在备份目录内（纵深防御）
		writeErr(w, http.StatusBadRequest, errBadBackupName.Error())
		return
	}
	if _, err := os.Stat(full); err != nil {
		writeErr(w, http.StatusNotFound, "找不到这个备份文件（可能已被清理）")
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", "attachment; filename="+name)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeFile(w, r, full)
}

func (s *server) handleRestore(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Conn      string `json:"conn"`
		DB        string `json:"db"`
		File      string `json:"file"`
		ConfirmDB string `json:"confirm_db"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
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
	db := strings.TrimSpace(req.DB)
	file := strings.TrimSpace(req.File)
	if !isIdent(db) {
		writeErr(w, http.StatusBadRequest, "请指定要恢复到的库（库名只能用字母、数字、下划线、$）")
		return
	}
	if !validBackupName(file) {
		writeErr(w, http.StatusBadRequest, errBadBackupName.Error())
		return
	}
	if strings.TrimSpace(req.ConfirmDB) != db {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("恢复会覆盖「%s」里现有的数据：请在确认框里输入库名「%s」再继续", db, db))
		return
	}
	// 先自动备份：恢复是最容易「一觉醒来数据没了」的操作，
	// 备份失败就直接放弃恢复——宁可不恢复，也不能让人没有退路。
	backupName, backupSize, err := s.runBackup(r.Context(), c, db)
	if err != nil {
		s.audit(r, "db.restore", levelDestructive, targetLabel(c, db), "failed", "自动备份失败，已放弃恢复: "+err.Error())
		writeErr(w, http.StatusInternalServerError, "恢复前的自动备份失败，已放弃恢复（避免把库改坏又没有退路）："+err.Error())
		return
	}
	start := s.now()
	restoreErr := s.runRestore(r.Context(), c, db, file)
	dur := s.now().Sub(start).Milliseconds()
	if restoreErr != nil {
		s.audit(r, "db.restore", levelDestructive, targetLabel(c, db), "failed",
			fmt.Sprintf("file=%s 自动备份=%s: %v", file, backupName, restoreErr))
		writeErr(w, http.StatusInternalServerError,
			fmt.Sprintf("恢复失败：%v。恢复前的自动备份在 %s（%d 字节），可以先查这个文件", restoreErr, backupName, backupSize))
		return
	}
	s.audit(r, "db.restore", levelDestructive, targetLabel(c, db), "ok",
		fmt.Sprintf("file=%s 自动备份=%s %dms", file, backupName, dur))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "file": file, "db": db, "backup": backupName,
		"backup_size": backupSize, "duration_ms": dur,
	})
}
