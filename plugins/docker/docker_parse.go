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
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

type psRow struct {
	ID        string `json:"ID"`
	Names     string `json:"Names"`
	Image     string `json:"Image"`
	State     string `json:"State"`
	Status    string `json:"Status"`
	Ports     string `json:"Ports"`
	CreatedAt string `json:"CreatedAt"`
	Mounts    string `json:"Mounts"`
	Networks  string `json:"Networks"`
}

// Container 是容器列表里的一行。
type Container struct {
	ID         string `json:"id"`
	ShortID    string `json:"short_id"`
	Name       string `json:"name"`
	Image      string `json:"image"`
	State      string `json:"state"`
	Status     string `json:"status"`
	Ports      string `json:"ports"`
	PortsHuman string `json:"ports_human"`
	Created    string `json:"created"`

	// mounts / networks 不对外暴露，只用来推算「哪些卷、哪些网络正被使用」——
	// docker volume ls 本身不告诉你在用情况，靠容器列表倒推比逐个 inspect 便宜得多。
	mounts   string
	networks string
}

func (c Container) running() bool { return c.State == "running" }

// parseContainers 解析 `docker ps --format '{{json .}}'` 的逐行输出。
func parseContainers(out string) ([]Container, error) {
	var list []Container
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row psRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return nil, fmt.Errorf("解析容器列表失败（这一行不是合法 JSON）: %s", truncateForErr(line))
		}
		name := row.Names
		if i := strings.IndexByte(name, ','); i >= 0 {
			name = name[:i]
		}
		list = append(list, Container{
			ID:         row.ID,
			ShortID:    shortID(row.ID),
			Name:       strings.TrimSpace(name),
			Image:      row.Image,
			State:      row.State,
			Status:     row.Status,
			Ports:      row.Ports,
			PortsHuman: humanPorts(row.Ports),
			Created:    row.CreatedAt,
			mounts:     row.Mounts,
			networks:   row.Networks,
		})
	}
	return list, nil
}

func shortID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// humanPorts 把 "0.0.0.0:8080->80/tcp, :::8080->80/tcp" 压成 "8080→80/tcp"：
// 同一条映射 docker 会同时给 IPv4 与 IPv6 两行，直接展示会让人以为开了两个端口。
func humanPorts(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	var out []string
	seen := make(map[string]bool, 4)
	for _, part := range strings.Split(raw, ",") {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}
		if i := strings.Index(item, "->"); i >= 0 {
			left, right := item[:i], item[i+2:]
			for _, prefix := range []string{"0.0.0.0:", "[::]:", ":::"} {
				left = strings.TrimPrefix(left, prefix)
			}
			item = left + "→" + right
		}
		if seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	return strings.Join(out, "，")
}

// usedVolumes 从容器列表里倒推「哪些具名卷正被挂载」。
// / 开头的项是 bind mount（宿主机目录），不是卷，跳过。
func usedVolumes(containers []Container) map[string]bool {
	used := make(map[string]bool, len(containers))
	for _, c := range containers {
		for _, item := range strings.Split(c.mounts, ",") {
			item = strings.TrimSpace(item)
			if item == "" || strings.HasPrefix(item, "/") {
				continue
			}
			name := item
			if i := strings.IndexByte(item, ':'); i >= 0 {
				name = item[:i]
			}
			if name != "" {
				used[name] = true
			}
		}
	}
	return used
}

// networksInUse 统计每个网络上有多少个容器（docker network ls 不提供这个数字）。
func networksInUse(containers []Container) map[string]int {
	count := make(map[string]int, 4)
	for _, c := range containers {
		for _, n := range strings.Split(c.networks, ",") {
			n = strings.TrimSpace(n)
			if n == "" {
				continue
			}
			count[n]++
		}
	}
	return count
}

type imgRow struct {
	ID         string `json:"ID"`
	Repository string `json:"Repository"`
	Tag        string `json:"Tag"`
	Size       string `json:"Size"`
	CreatedAt  string `json:"CreatedAt"`
}

// Image 是镜像列表里的一行。dangling（悬空镜像）没有仓库名和标签，rmi 只能用 ID。
type Image struct {
	ID       string `json:"id"`
	ShortID  string `json:"short_id"`
	RepoTag  string `json:"repo_tag"`
	Size     string `json:"size"`
	Created  string `json:"created"`
	Dangling bool   `json:"dangling"`
}

func parseImages(out string) ([]Image, error) {
	var list []Image
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row imgRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return nil, fmt.Errorf("解析镜像列表失败（这一行不是合法 JSON）: %s", truncateForErr(line))
		}
		dangling := row.Repository == "<none>" || row.Tag == "<none>"
		repoTag := row.Repository + ":" + row.Tag
		if dangling {
			repoTag = "<none>:<none>"
		}
		list = append(list, Image{
			ID:       row.ID,
			ShortID:  shortID(strings.TrimPrefix(row.ID, "sha256:")),
			RepoTag:  repoTag,
			Size:     row.Size,
			Created:  row.CreatedAt,
			Dangling: dangling,
		})
	}
	return list, nil
}

type volRow struct {
	Name       string `json:"Name"`
	Driver     string `json:"Driver"`
	Mountpoint string `json:"Mountpoint"`
}

// Volume 是卷列表里的一行。InUse 由容器列表倒推，用于「只允许删未使用卷」这条硬规则。
type Volume struct {
	Name       string `json:"name"`
	Driver     string `json:"driver"`
	Mountpoint string `json:"mountpoint"`
	InUse      bool   `json:"in_use"`
}

func parseVolumes(out string) ([]Volume, error) {
	var list []Volume
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row volRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return nil, fmt.Errorf("解析卷列表失败（这一行不是合法 JSON）: %s", truncateForErr(line))
		}
		list = append(list, Volume{Name: row.Name, Driver: row.Driver, Mountpoint: row.Mountpoint})
	}
	return list, nil
}

type netRow struct {
	ID     string `json:"ID"`
	Name   string `json:"Name"`
	Driver string `json:"Driver"`
	Scope  string `json:"Scope"`
}

// Network 是网络列表里的一行（只读）。Containers 是挂在这个网络上的容器数。
type Network struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Driver     string `json:"driver"`
	Scope      string `json:"scope"`
	Containers int    `json:"containers"`
}

func parseNetworks(out string) ([]Network, error) {
	var list []Network
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row netRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return nil, fmt.Errorf("解析网络列表失败（这一行不是合法 JSON）: %s", truncateForErr(line))
		}
		list = append(list, Network{ID: shortID(row.ID), Name: row.Name, Driver: row.Driver, Scope: row.Scope})
	}
	return list, nil
}

type dfRow struct {
	Type        string `json:"Type"`
	TotalCount  string `json:"TotalCount"`
	Active      string `json:"Active"`
	Size        string `json:"Size"`
	Reclaimable string `json:"Reclaimable"`
}

// DiskRow 是 `docker system df` 的一行（镜像/容器/卷/构建缓存各一行）。
type DiskRow struct {
	Type        string `json:"type"`
	TotalCount  string `json:"total_count"`
	Active      string `json:"active"`
	Size        string `json:"size"`
	Reclaimable string `json:"reclaimable"`
}

// parseDiskUsage 解析 docker system df，并把各行的 Size 累加成总占用。
func parseDiskUsage(out string) ([]DiskRow, int64, error) {
	var rows []DiskRow
	var total int64
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row dfRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return nil, 0, fmt.Errorf("解析磁盘占用失败（这一行不是合法 JSON）: %s", truncateForErr(line))
		}
		rows = append(rows, DiskRow{
			Type: row.Type, TotalCount: row.TotalCount, Active: row.Active,
			Size: row.Size, Reclaimable: row.Reclaimable,
		})
		if n, ok := parseSize(row.Size); ok {
			total += n
		}
	}
	return rows, total, nil
}

// parseSize 解析 docker 的尺寸写法（"3.9GB"、"120MB"、"0B"、"1.055GB"）。
// 注意按后缀从长到短匹配：先判 "B" 会把 "GB" 也吃掉。
func parseSize(s string) (int64, bool) {
	t := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(s), " ", ""))
	if t == "" || t == "N/A" {
		return 0, false
	}
	units := []struct {
		suffix string
		mult   int64
	}{
		{"TIB", 1 << 40}, {"GIB", 1 << 30}, {"MIB", 1 << 20}, {"KIB", 1 << 10},
		{"TB", 1 << 40}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10},
		{"B", 1},
	}
	mult := int64(1)
	for _, u := range units {
		if strings.HasSuffix(t, u.suffix) {
			mult = u.mult
			t = strings.TrimSuffix(t, u.suffix)
			break
		}
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
	if err != nil {
		return 0, false
	}
	return int64(f * float64(mult)), true
}

// formatBytes 把字节数说成人话，用于「磁盘占用」与日志截断提示。
func formatBytes(n int64) string {
	const k = 1024.0
	f := float64(n)
	switch {
	case f >= k*k*k*k:
		return fmt.Sprintf("%.1f TB", f/(k*k*k*k))
	case f >= k*k*k:
		return fmt.Sprintf("%.1f GB", f/(k*k*k))
	case f >= k*k:
		return fmt.Sprintf("%.0f MB", f/(k*k))
	case f >= k:
		return fmt.Sprintf("%.0f KB", f/k)
	}
	return fmt.Sprintf("%d B", n)
}

// capTail 把日志截到 limit 字节以内，并明确告诉用户「被截断了」。
// 静默截断最坑：人会以为容器就输出到这里，排查时白忙一场。
func capTail(s string, limit int) (string, bool) {
	return capTailLabel(s, limit, "日志")
}

// capTailLabel 与 capTail 同义，label 用于区分「日志」和「任务输出」。
func capTailLabel(s string, limit int, label string) (string, bool) {
	if len(s) <= limit {
		return s, false
	}
	head := len(s) - limit
	// 尽量从整行开始，别让第一条日志只剩半句
	if i := strings.IndexByte(s[head:], '\n'); i >= 0 && head+i+1 < len(s) {
		head += i + 1
	}
	marker := fmt.Sprintf("…（%s过长，只显示最后 %s，已截断）\n", label, formatBytes(int64(len(s)-head)))
	return marker + s[head:], true
}

func truncateForErr(s string) string {
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}

type inspectRaw struct {
	ID      string `json:"Id"`
	Name    string `json:"Name"`
	Image   string `json:"Image"`
	Created string `json:"Created"`
	State   struct {
		Status     string `json:"Status"`
		Running    bool   `json:"Running"`
		StartedAt  string `json:"StartedAt"`
		FinishedAt string `json:"FinishedAt"`
	} `json:"State"`
	Config struct {
		Image      string   `json:"Image"`
		Cmd        []string `json:"Cmd"`
		Entrypoint []string `json:"Entrypoint"`
	} `json:"Config"`
	HostConfig struct {
		RestartPolicy struct {
			Name string `json:"Name"`
		} `json:"RestartPolicy"`
	} `json:"HostConfig"`
	Mounts []struct {
		Type        string `json:"Type"`
		Name        string `json:"Name"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
		Mode        string `json:"Mode"`
		RW          bool   `json:"RW"`
	} `json:"Mounts"`
	NetworkSettings struct {
		Ports    map[string][]portBind `json:"Ports"`
		Networks map[string]struct {
			IPAddress string `json:"IPAddress"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

// portBind 是 docker inspect 里的一条端口绑定（注意 docker 自己把 HostIP 写成了 HostIp）。
type portBind struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

// Mount 是一条挂载（卷或宿主机目录）。
type Mount struct {
	Type        string `json:"type"`
	Name        string `json:"name,omitempty"`
	Source      string `json:"source"`
	Destination string `json:"destination"`
	ReadOnly    bool   `json:"read_only"`
}

// ContainerDetail 是「详情」接口的返回。
type ContainerDetail struct {
	ID            string   `json:"id"`
	ShortID       string   `json:"short_id"`
	Name          string   `json:"name"`
	Image         string   `json:"image"`
	State         string   `json:"state"`
	Running       bool     `json:"running"`
	StartedAt     string   `json:"started_at"`
	FinishedAt    string   `json:"finished_at,omitempty"`
	Created       string   `json:"created"`
	Command       string   `json:"command"`
	RestartPolicy string   `json:"restart_policy"`
	Ports         string   `json:"ports"`
	Mounts        []Mount  `json:"mounts"`
	Networks      []string `json:"networks"`
}

func parseInspect(out string) (ContainerDetail, error) {
	out = strings.TrimSpace(out)
	if out == "" {
		return ContainerDetail{}, errors.New("docker inspect 没有输出")
	}
	var raw inspectRaw
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return ContainerDetail{}, fmt.Errorf("解析容器详情失败: %w", err)
	}
	d := ContainerDetail{
		ID:            raw.ID,
		ShortID:       shortID(raw.ID),
		Name:          strings.TrimPrefix(raw.Name, "/"),
		Image:         raw.Image,
		State:         raw.State.Status,
		Running:       raw.State.Running,
		StartedAt:     raw.State.StartedAt,
		Created:       raw.Created,
		RestartPolicy: raw.HostConfig.RestartPolicy.Name,
		Command:       strings.Join(append(append([]string{}, raw.Config.Entrypoint...), raw.Config.Cmd...), " "),
	}
	// 挂载一个都没有时也要返回空数组而不是 null，前端才能无脑 map
	d.Mounts = make([]Mount, 0, len(raw.Mounts))
	for _, m := range raw.Mounts {
		d.Mounts = append(d.Mounts, Mount{
			Type: m.Type, Name: m.Name, Source: m.Source,
			Destination: m.Destination, ReadOnly: !m.RW,
		})
	}
	d.Networks = make([]string, 0, len(raw.NetworkSettings.Networks))
	for name := range raw.NetworkSettings.Networks {
		d.Networks = append(d.Networks, name)
	}
	sort.Strings(d.Networks)
	d.Ports = humanInspectPorts(raw.NetworkSettings.Ports)
	if d.Name == "" {
		d.Name = d.ShortID
	}
	return d, nil
}

// humanInspectPorts 把 NetworkSettings.Ports（"80/tcp" → 宿主机端口列表）拼成 "8080→80/tcp"。
func humanInspectPorts(ports map[string][]portBind) string {
	if len(ports) == 0 {
		return ""
	}
	var out []string
	for cport, binds := range ports {
		if len(binds) == 0 {
			out = append(out, cport+"（仅容器网络可达）")
			continue
		}
		for _, b := range binds {
			host := b.HostPort
			if host == "" {
				continue
			}
			out = append(out, host+"→"+cport)
		}
	}
	sort.Strings(out)
	return strings.Join(out, "，")
}
