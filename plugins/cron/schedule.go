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

// 本文件只做纯逻辑：cron 表达式解析、说人话、算下次运行时间。
// 独立成文件是为了能被单测完整覆盖——面板里最容易出错、也最该说人话的就是这层。

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// schedule 是一个解析后的 5 段 cron 表达式。
type schedule struct {
	minute, hour, dom, month, dow []int
	raw                           string
	macro                         string // 原始宏（@daily 等），用于展示
}

var weekdayNames = []string{"周日", "周一", "周二", "周三", "周四", "周五", "周六"}

// parseSchedule 解析 5 段表达式（支持 * , - / 与常见宏）。
func parseSchedule(expr string) (*schedule, error) {
	raw := strings.TrimSpace(expr)
	if raw == "" {
		return nil, fmt.Errorf("时间表达式不能为空")
	}
	fields := strings.Fields(raw)
	if len(fields) == 1 && strings.HasPrefix(fields[0], "@") {
		switch strings.ToLower(fields[0]) {
		case "@yearly", "@annually":
			return parseScheduleFields([]string{"0", "0", "1", "1", "*"}, raw, "@yearly")
		case "@monthly":
			return parseScheduleFields([]string{"0", "0", "1", "*", "*"}, raw, "@monthly")
		case "@weekly":
			return parseScheduleFields([]string{"0", "0", "*", "*", "0"}, raw, "@weekly")
		case "@daily", "@midnight":
			return parseScheduleFields([]string{"0", "0", "*", "*", "*"}, raw, "@daily")
		case "@hourly":
			return parseScheduleFields([]string{"0", "*", "*", "*", "*"}, raw, "@hourly")
		case "@reboot":
			// @reboot 没有「下次运行时间」，只用于展示与保存
			return &schedule{raw: raw, macro: "@reboot"}, nil
		default:
			return nil, fmt.Errorf("不认识的快捷写法 %s（支持 @hourly @daily @weekly @monthly @yearly @reboot）", fields[0])
		}
	}
	if len(fields) != 5 {
		return nil, fmt.Errorf("时间表达式要写 5 段（分 时 日 月 周），当前是 %d 段：%q", len(fields), raw)
	}
	return parseScheduleFields(fields, raw, "")
}

func parseScheduleFields(fields []string, raw, macro string) (*schedule, error) {
	s := &schedule{raw: raw, macro: macro}
	var err error
	if s.minute, err = parseField(fields[0], 0, 59, "分钟"); err != nil {
		return nil, err
	}
	if s.hour, err = parseField(fields[1], 0, 23, "小时"); err != nil {
		return nil, err
	}
	if s.dom, err = parseField(fields[2], 1, 31, "日"); err != nil {
		return nil, err
	}
	if s.month, err = parseField(fields[3], 1, 12, "月"); err != nil {
		return nil, err
	}
	if s.dow, err = parseField(fields[4], 0, 7, "星期"); err != nil {
		return nil, err
	}
	// cron 里 0 和 7 都表示周日：映射后必须重新排序去重，
	// 否则 "*" 会得到 [0..6,0] 这样 8 个值，"每天"就会误判成"每周"。
	for i, d := range s.dow {
		if d == 7 {
			s.dow[i] = 0
		}
	}
	sort.Ints(s.dow)
	s.dow = dedupInts(s.dow)
	return s, nil
}

// parseField 解析单个字段：支持 *、a、a-b、*/n、a-b/n、逗号列表。
func parseField(field string, min, max int, label string) ([]int, error) {
	field = strings.TrimSpace(field)
	if field == "" {
		return nil, fmt.Errorf("%s 段为空", label)
	}
	var out []int
	for _, part := range strings.Split(field, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("%s 段有空的取值（多余的逗号？）", label)
		}
		step := 1
		if i := strings.Index(part, "/"); i >= 0 {
			n, err := strconv.Atoi(part[i+1:])
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("%s 段的步长 %q 不是正整数", label, part[i+1:])
			}
			step = n
			part = part[:i]
		}
		lo, hi := min, max
		switch {
		case part == "*":
			// 保持 min..max
		case strings.Contains(part, "-"):
			ab := strings.SplitN(part, "-", 2)
			a, err1 := strconv.Atoi(strings.TrimSpace(ab[0]))
			b, err2 := strconv.Atoi(strings.TrimSpace(ab[1]))
			if err1 != nil || err2 != nil {
				return nil, fmt.Errorf("%s 段的范围 %q 写法不对（应形如 1-5）", label, part)
			}
			lo, hi = a, b
		default:
			v, err := strconv.Atoi(part)
			if err != nil {
				return nil, fmt.Errorf("%s 段里的 %q 既不是数字也不是 * 或范围", label, part)
			}
			lo, hi = v, v
		}
		if lo < min || hi > max {
			return nil, fmt.Errorf("%s 段的取值范围是 %d-%d，当前写了 %d-%d", label, min, max, lo, hi)
		}
		if lo > hi {
			return nil, fmt.Errorf("%s 段的起始值 %d 大于结束值 %d", label, lo, hi)
		}
		for v := lo; v <= hi; v += step {
			out = append(out, v)
		}
	}
	sort.Ints(out)
	return dedupInts(out), nil
}

func dedupInts(in []int) []int {
	out := in[:0]
	last := -1
	for _, v := range in {
		if v != last {
			out = append(out, v)
			last = v
		}
	}
	return out
}

func (s *schedule) has(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// Next 计算下一次运行时间；@reboot 返回零值。
func (s *schedule) Next(from time.Time) (time.Time, bool) {
	if s == nil || s.macro == "@reboot" || len(s.minute) == 0 {
		return time.Time{}, false
	}
	t := from.Truncate(time.Minute).Add(time.Minute)
	// cron 的「日/周」是 or 关系：两个都受限时任一满足即可；只有一个受限时按那个判断。
	domStar := len(s.dom) == 31
	dowStar := len(s.dow) == 7
	limit := t.AddDate(1, 0, 0) // 最多往后找一年（2 月 29 日这类最坏情况）
	for t.Before(limit) {
		if s.has(s.month, int(t.Month())) {
			domOK := s.has(s.dom, t.Day())
			dowOK := s.has(s.dow, int(t.Weekday()))
			dayOK := false
			switch {
			case domStar && dowStar:
				dayOK = true
			case domStar:
				dayOK = dowOK
			case dowStar:
				dayOK = domOK
			default:
				dayOK = domOK || dowOK
			}
			if dayOK && s.has(s.hour, t.Hour()) && s.has(s.minute, t.Minute()) {
				return t, true
			}
		}
		t = t.Add(time.Minute)
	}
	return time.Time{}, false
}

// Human 把表达式说成人话（中文），尽量短且准确。
func (s *schedule) Human() string {
	if s == nil {
		return "（无效）"
	}
	if s.macro != "" {
		switch s.macro {
		case "@hourly":
			return "每小时整点"
		case "@daily":
			return "每天 0 点"
		case "@weekly":
			return "每周日 0 点"
		case "@monthly":
			return "每月 1 日 0 点"
		case "@yearly":
			return "每年 1 月 1 日 0 点"
		case "@reboot":
			return "开机时运行一次"
		}
	}

	allHour := full(s.hour, 0, 23)
	allDom := full(s.dom, 1, 31)
	allMonth := full(s.month, 1, 12)
	allDow := full(s.dow, 0, 6)

	// 每分钟 / 每 N 分钟
	if step := uniformStep(s.minute); step > 0 && allHour && allDom && allMonth && allDow {
		if step == 1 {
			return "每分钟"
		}
		return fmt.Sprintf("每 %d 分钟", step)
	}
	// 每小时（分钟字段固定或列举）
	if allHour && allDom && allMonth && allDow {
		if len(s.minute) == 1 {
			if s.minute[0] == 0 {
				return "每小时整点"
			}
			return fmt.Sprintf("每小时第 %d 分", s.minute[0])
		}
		return "每小时的第 " + joinInts(s.minute) + " 分"
	}
	// 每天 / 每周 / 每月 HH:MM（时与分都是单值）
	if len(s.minute) == 1 && len(s.hour) == 1 && allMonth {
		hm := fmt.Sprintf("%02d:%02d", s.hour[0], s.minute[0])
		switch {
		case allDom && allDow:
			return "每天 " + hm
		case allDom && !allDow:
			if len(s.dow) == 5 && s.has(s.dow, 1) && s.has(s.dow, 2) && s.has(s.dow, 3) && s.has(s.dow, 4) && s.has(s.dow, 5) {
				return "工作日 " + hm
			}
			days := make([]string, 0, len(s.dow))
			for _, d := range s.dow {
				if d >= 0 && d < len(weekdayNames) {
					days = append(days, weekdayNames[d])
				}
			}
			return strings.Join(days, "、") + " " + hm
		case !allDom && allDow:
			return "每月 " + joinInts(s.dom) + " 日 " + hm
		}
	}
	return "自定义：" + s.raw
}

func joinInts(list []int) string {
	parts := make([]string, 0, len(list))
	for _, v := range list {
		parts = append(parts, strconv.Itoa(v))
	}
	return strings.Join(parts, "、")
}

// uniformStep 判断列表是否是从首项开始、步长恒定的等差数列（含步长 1），是则返回步长。
func uniformStep(list []int) int {
	if len(list) < 2 {
		return 0
	}
	step := list[1] - list[0]
	if step <= 0 {
		return 0
	}
	for i := 2; i < len(list); i++ {
		if list[i]-list[i-1] != step {
			return 0
		}
	}
	return step
}

// full 判断 list 是否覆盖 [min,max] 的全部取值。
func full(list []int, min, max int) bool {
	if len(list) != max-min+1 {
		return false
	}
	for i, v := range list {
		if v != min+i {
			return false
		}
	}
	return true
}
