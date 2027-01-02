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

//go:build windows

package plugin

import "os"

// fileOwner 在 Windows 上不提供属主信息（ACL 与 Unix uid/gid 语义不同，
// 完整实现需引入额外依赖，此处以 "-" 降级，前端照常显示）。
func fileOwner(info os.FileInfo) string {
	return "-"
}
