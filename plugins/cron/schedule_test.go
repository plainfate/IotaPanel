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
	"testing"
	"time"
)

// TestParseScheduleFields 覆盖常见写法与错误写法。
// 这里守的是「用户写错时间时能被拦住，而不是写进 crontab 后静默不跑」。
func TestParseScheduleFields(t *testing.T) {
	ok := []string{
		"* * * * *", "*/5 * * * *", "0 3 * * *", "30 6 * * 1-5",
		"0 0 1 * *", "0 0 * * 0", "@daily", "@hourly", "@weekly", "@monthly", "@yearly", "@reboot",
		"1,15,30 * * * *", "0 9-18/2 * * *",
	}
	for _, expr := range ok {
		if _, err := parseSchedule(expr); err != nil {
			t.Errorf("%q 应该被接受，却报错: %v", expr, err)
		}
	}
	bad := []string{"", "   ", "* * * *", "* * * * * *", "60 * * * *", "* 24 * * *", "* * 0 * *",
		"* * * 13 *", "* * * * 8", "*/0 * * * *", "1-5-9 * * * *", "abc * * * *", "@sometimes"}
	for _, expr := range bad {
		if _, err := parseSchedule(expr); err == nil {
			t.Errorf("%q 应该被拒绝，却通过了", expr)
		}
	}
}

// TestScheduleHuman 守「说人话」的质量：常见频率必须翻成人能一眼看懂的句子。
func TestScheduleHuman(t *testing.T) {
	cases := map[string]string{
		"* * * * *":      "每分钟",
		"*/5 * * * *":    "每 5 分钟",
		"*/15 * * * *":   "每 15 分钟",
		"0 * * * *":      "每小时整点",
		"15 * * * *":     "每小时第 15 分",
		"0 3 * * *":      "每天 03:00",
		"30 6 * * 1-5":   "工作日 06:30",
		"0 2 * * 1":      "周一 02:00",
		"0 0 1 * *":      "每月 1 日 00:00",
		"@daily":         "每天 0 点",
		"@hourly":        "每小时整点",
		"@reboot":        "开机时运行一次",
		"0 9-18/2 * * *": "自定义：0 9-18/2 * * *",
	}
	for expr, want := range cases {
		sc, err := parseSchedule(expr)
		if err != nil {
			t.Fatalf("%q 解析失败: %v", expr, err)
		}
		if got := sc.Human(); got != want {
			t.Errorf("%q 的人话 = %q，期望 %q", expr, got, want)
		}
	}
}

// TestScheduleNext 守「下次运行时间」的计算。
func TestScheduleNext(t *testing.T) {
	base := time.Date(2026, 11, 30, 10, 7, 0, 0, time.Local) // 周一

	cases := []struct {
		expr string
		want string
	}{
		{"*/5 * * * *", "2026-11-30 10:10"},
		{"0 3 * * *", "2026-12-01 03:00"},    // 今天 3 点已过 → 明天
		{"30 6 * * 1-5", "2026-12-01 06:30"}, // 周二
		{"0 0 1 * *", "2026-12-01 00:00"},    // 下个月 1 日
		{"0 2 * * 1", "2026-12-07 02:00"},    // 下周一
	}
	for _, c := range cases {
		sc, err := parseSchedule(c.expr)
		if err != nil {
			t.Fatalf("%q 解析失败: %v", c.expr, err)
		}
		got, ok := sc.Next(base)
		if !ok {
			t.Errorf("%q 应该能算出下次时间", c.expr)
			continue
		}
		if s := got.Format("2006-01-02 15:04"); s != c.want {
			t.Errorf("%q 下次运行 = %s，期望 %s", c.expr, s, c.want)
		}
	}

	// @reboot 没有「下次运行时间」
	sc, _ := parseSchedule("@reboot")
	if _, ok := sc.Next(base); ok {
		t.Error("@reboot 不应算出下次运行时间")
	}
}
