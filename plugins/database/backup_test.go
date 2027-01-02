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
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestValidBackupName 守备份文件名白名单：这是唯一能间接指定「读哪个文件」的参数。
func TestValidBackupName(t *testing.T) {
	valid := []string{
		"app_db-20261130-221500.sql.gz",
		"a.sql.gz",
		"_logs-20260101-000000.sql.gz",
		"db$1-20261130-221500.sql.gz",
	}
	for _, name := range valid {
		if !validBackupName(name) {
			t.Errorf("%q 应该通过文件名白名单", name)
		}
	}
	invalid := []string{
		"", "..", "../x.sql.gz", "../../etc/passwd", "/etc/passwd",
		`..\x.sql.gz`, "sub/x.sql.gz", `sub\x.sql.gz`,
		"x.sql", "x.sql.gz.part", "x.sql.gz/", ".sql.gz",
		"a..b.sql.gz", "na me.sql.gz", "x;rm -rf /.sql.gz", "$(id).sql.gz",
		"x.sql.gz\x00.png", strings.Repeat("a", 210) + ".sql.gz",
	}
	for _, name := range invalid {
		if validBackupName(name) {
			t.Errorf("%q 不该通过文件名白名单", name)
		}
	}
}

// TestPlanDump 命令生成断言：一致性参数齐全、库名在最后、密码不进命令行。
func TestPlanDump(t *testing.T) {
	c := Connection{Host: "db.internal", Port: 3307, User: "backup", Password: "dump-secret", Charset: "utf8mb4"}
	req := planDump(c, "app_db", "/run/iota/cred.cnf")

	if req.Name != "mysqldump" {
		t.Fatalf("可执行文件应为 mysqldump，实际 %q", req.Name)
	}
	joined := strings.Join(req.Args, " ")
	for _, want := range []string{
		"--defaults-extra-file=/run/iota/cred.cnf",
		"--single-transaction",
		"--routines",
		"--triggers",
		"--no-tablespaces",
		"--hex-blob",
		"-h db.internal",
		"-P 3307",
		"-u backup",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("参数里缺 %q，实际: %s", want, joined)
		}
	}
	if got := req.Args[len(req.Args)-1]; got != "app_db" {
		t.Errorf("库名应作为最后一个位置参数，实际 %q", got)
	}
	if strings.Contains(joined, "dump-secret") {
		t.Errorf("密码不能出现在命令行里: %s", joined)
	}
	if req.Stdin != nil {
		t.Errorf("mysqldump 不需要 stdin")
	}
	// 把真实生成的命令打出来：这是「命令预览」能被人肉复核的依据
	t.Logf("mysqldump %s", strings.Join(req.Args, " "))
}

// TestDumpHasNoConnectTimeout 守「MariaDB 的 mysqldump 不认 --connect-timeout」。
//
// 2026-12-06 在 174（MariaDB 10.11 / mysqldump 10.19）上实测：这个 MySQL 专有参数一旦带上，
// 备份直接失败——"mysqldump: unknown variable 'connect-timeout=5'"。
// 插件号称 MySQL/MariaDB 都能用，所以连接超时只能加给 mysql 客户端，不能进 mysqldump。
func TestDumpHasNoConnectTimeout(t *testing.T) {
	c := Connection{Host: "127.0.0.1", Port: 3306, User: "u", Password: "p", Charset: "utf8mb4"}

	dump := planDump(c, "app_db", "/run/iota/cred.cnf")
	if joined := strings.Join(dump.Args, " "); strings.Contains(joined, "--connect-timeout") {
		t.Errorf("mysqldump 不能带 --connect-timeout（MariaDB 会报 unknown variable）: %s", joined)
	}
	// --defaults-extra-file 必须仍是第一个：客户端只在这个位置读它
	if len(dump.Args) == 0 || !strings.HasPrefix(dump.Args[0], "--defaults-extra-file=") {
		t.Errorf("--defaults-extra-file 必须排在第一个，实际 %v", dump.Args)
	}

	// 反过来：mysql 客户端（查询/恢复）必须保留超时，否则连不上的库会把请求吊死
	if joined := strings.Join(mysqlArgs(c, "/run/iota/cred.cnf", "", true), " "); !strings.Contains(joined, "--connect-timeout=5") {
		t.Errorf("mysql 客户端应保留 --connect-timeout=5，实际: %s", joined)
	}
	if joined := strings.Join(planRestore(c, "app_db", "/run/iota/cred.cnf").Args, " "); !strings.Contains(joined, "--connect-timeout=5") {
		t.Errorf("恢复用的 mysql 客户端应保留 --connect-timeout=5，实际: %s", joined)
	}
}

// TestPlanRestore 命令生成断言：恢复把 gzip 解压后的流喂给 mysql 的 stdin。
func TestPlanRestore(t *testing.T) {
	c := Connection{Host: "127.0.0.1", Port: 3306, User: "root", Password: "restore-secret", Charset: "utf8mb4"}
	req := planRestore(c, "app_db", "/run/iota/cred.cnf")

	if req.Name != "mysql" {
		t.Fatalf("可执行文件应为 mysql，实际 %q", req.Name)
	}
	joined := strings.Join(req.Args, " ")
	for _, want := range []string{"--defaults-extra-file=/run/iota/cred.cnf", "--batch", "--binary-mode", "-D app_db"} {
		if !strings.Contains(joined, want) {
			t.Errorf("参数里缺 %q，实际: %s", want, joined)
		}
	}
	if strings.Contains(joined, "restore-secret") {
		t.Errorf("密码不能出现在命令行里: %s", joined)
	}
	// 恢复必须能用二进制模式跑，否则 mysqldump --hex-blob 的类型数据会出错
	if strings.Contains(joined, "--single-transaction") {
		t.Errorf("恢复命令不该带 mysqldump 的参数: %s", joined)
	}
	t.Logf("mysql %s  (stdin = gzip 解压后的 SQL 流)", strings.Join(req.Args, " "))
}

// TestBackupFileName 守命名规则：<库名>-<时间戳>.sql.gz
func TestBackupFileName(t *testing.T) {
	ts := time.Date(2026, 11, 30, 22, 15, 0, 0, time.Local)
	got := backupFileName("app_db", ts)
	if got != "app_db-20261130-221500.sql.gz" {
		t.Fatalf("备份文件名不对: %q", got)
	}
	if !validBackupName(got) {
		t.Fatalf("自己生成的文件名必须能通过白名单: %q", got)
	}
	if backupDBName(got) != "app_db" {
		t.Fatalf("从文件名反推库名错误: %q", backupDBName(got))
	}
}

// TestLimitingWriter 守 2GB 上限：超限必须报错中止，而不是把磁盘写满。
func TestLimitingWriter(t *testing.T) {
	var buf bytes.Buffer
	lw := &limitingWriter{w: &buf, limit: 10}
	if _, err := lw.Write([]byte("12345")); err != nil {
		t.Fatalf("未超限不该报错: %v", err)
	}
	if _, err := lw.Write([]byte("67890")); err != nil {
		t.Fatalf("刚好到上限不该报错: %v", err)
	}
	if _, err := lw.Write([]byte("1")); !errors.Is(err, errBackupTooLarge) {
		t.Fatalf("超限应返回 errBackupTooLarge，实际 %v", err)
	}
	if buf.Len() != 10 {
		t.Fatalf("超限后不该再写入，实际 %d 字节", buf.Len())
	}
	if !strings.Contains(errBackupTooLarge.Error(), "上限") {
		t.Fatalf("错误文案要让用户知道发生了什么: %s", errBackupTooLarge)
	}
}

// TestPrepareCommandRejectsUnknownActions 守启停白名单：unit 与 action 都只能是已知值。
func TestPlanSystemctl(t *testing.T) {
	req, err := planSystemctl("restart", "mariadb.service")
	if err != nil {
		t.Fatalf("合法的启停命令不该报错: %v", err)
	}
	if req.Name != "systemctl" || strings.Join(req.Args, " ") != "restart mariadb.service" {
		t.Fatalf("命令生成错误: %s %v", req.Name, req.Args)
	}
	for _, bad := range [][2]string{
		{"enable", "mariadb.service"},          // 不在白名单的动作
		{"start", "mariadb.service --now"},     // 想塞第二个参数
		{"start", "--force.service"},           // 想把参数当 unit
		{"start", "mariadb"},                   // 没有 .service 后缀
		{"start", ""},                          // 空
		{"start", "mariadb.service; rm -rf /"}, // 命令拼接
		{"stop", "../../etc/systemd/system/evil.service"},
	} {
		if _, err := planSystemctl(bad[0], bad[1]); err == nil {
			t.Errorf("planSystemctl(%q, %q) 应该被拒", bad[0], bad[1])
		}
	}
}

// TestPlanInstallWhitelist 守安装白名单：只允许那两个包名。
func TestPlanInstallWhitelist(t *testing.T) {
	req, err := planInstall("mariadb-server")
	if err != nil {
		t.Fatalf("白名单包名不该被拒: %v", err)
	}
	if req.Name != "apt-get" || strings.Join(req.Args, " ") != "install -y mariadb-server" {
		t.Fatalf("安装命令生成错误: %s %v", req.Name, req.Args)
	}
	if !strings.Contains(strings.Join(req.Env, " "), "DEBIAN_FRONTEND=noninteractive") {
		t.Fatalf("apt 必须非交互执行: %v", req.Env)
	}
	for _, bad := range []string{"nginx", "mariadb-server; rm -rf /", "mysql-client", "", "--force"} {
		if _, err := planInstall(bad); err == nil {
			t.Errorf("planInstall(%q) 应该被拒", bad)
		}
	}
}
