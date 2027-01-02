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

//go:build !linux && !darwin && !windows

package plugin

import "net/http"

// handleDisks 兜底实现：未知平台不提供磁盘清单，返回空数组保证前端正常渲染。
func handleDisks(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"disks": []diskInfo{}, "unsupported": true})
}
