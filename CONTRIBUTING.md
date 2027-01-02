# 贡献指南

[README](README.md) · [开发文档](DEVELOPMENT.md) · [English](CONTRIBUTING.en.md)

感谢你愿意为 IotaPanel 做贡献。本项目以 **Apache-2.0** 许可证发布；提交代码、文档或插件即表示你同意以同一许可证发布这些内容。

## 开始之前

- 先读 [README.md](README.md) 和 [DEVELOPMENT.md](DEVELOPMENT.md)，了解微内核、插件进程模型与构建方式。
- 需要 Go **1.25+**；Windows 上运行 `build.sh` / `package.sh` 请使用 **Git Bash**。
- 建议先跑一遍现有测试，确认本地环境正常：

```bash
gofmt -l .            # 应无输出
go vet ./...
go test ./...
./build.sh
```

可选验证：

```bash
go test -tags e2e ./internal/e2e/   # 端到端：真编译、真起进程、真走令牌
./scripts/e2e-plugins.sh            # 官方插件冒烟
go test -race ./...                 # 并发/数据竞争检查（较慢，CI 会跑）
```

## 分支与 PR 规则

`main` 受仓库规则集 `test` 保护：

- 禁止删除 `main`、禁止强推 `main`。
- 所有改动必须通过 **Pull Request**；PR 合并需要 **1 个 approval**，并需要 **code owner review**。
- `.github/CODEOWNERS` 把 `*` 指向 `@plainfate`，因此 PR 需要维护者 `@plainfate` 批准。
- 维护者 `@plainfate` 拥有规则集 bypass，可直接推 `main`；其他有写权限的协作者和外部贡献者必须走 PR。
- 允许的合并方式：merge / squash / rebase；新 push 会使旧 approval 失效。
- 合并后请删除临时分支。

### 推荐流程

1. 从 `main` 拉分支，例如 `git switch -c fix/xxx`。
2. 保持改动聚焦；不要在一个 PR 里混入无关重构。
3. 完成本地验证（见上）。
4. 提交，提交信息建议使用 `feat(scope):` / `fix(scope):` / `docs:` / `chore:` 前缀。
5. 推送分支并开 PR；PR 描述请写清：改了什么、为什么、怎么验证、影响哪些平台。
6. 等待维护者 review；按意见修改并重新跑测试。
7. 合并后删除临时分支。

## 代码与文档约定

- Go 代码必须 `gofmt`，并通过 `go vet ./...` 与 `go test ./...`；逻辑改动请补测试。
- 插件必须监听核心注入的 `$PLUGIN_PORT`，默认 `bind: 127.0.0.1`，不要依赖共享内存或进程内调用。
- 前端使用共享主题 token 与中英文文案约定，不要写死配色或硬编码中文（见 DEVELOPMENT.md 4.8 与 5.6）。
- 不要提交密钥、令牌、`.env`、`dist/`、`bin/`、`internal/embed/plugins/` 构建产物（`.keep` 除外）。
- 用户可见的改动请同步 `CHANGELOG.md`；文档改动请同步中文与英文版本（`README.md` / `README.en.md`、`DEVELOPMENT.md` / `DEVELOPMENT.en.md`）。
- 新增官方插件时，按 DEVELOPMENT.md 第 8 节更新 `scripts/plugins.sh` 的 `ALL_PLUGINS` / `plugin_list()`，并补 README、DEVELOPMENT 附录和 CHANGELOG。

## 安全报告

请不要在公开 issue 里披露未修复的安全问题。优先使用 GitHub 仓库的 **Security → Report a vulnerability** 私下报告；如果该入口不可用，直接联系维护者。报告时请附上复现步骤、影响范围和受影响的版本。

## 许可证

IotaPanel 以 **Apache License 2.0** 发布。贡献内容同样按 Apache-2.0 授权；请保留版权声明与许可证副本。
