# Contributing

[README](README.en.md) · [Development](DEVELOPMENT.en.md) · [中文](CONTRIBUTING.md)

Thanks for your interest in contributing to IotaPanel. The project is released under the **Apache License 2.0**; by submitting code, documentation or a plugin you agree to license it under the same terms.

## Before you start

- Read [README.en.md](README.en.md) and [DEVELOPMENT.en.md](DEVELOPMENT.en.md) to understand the microkernel, the plugin process model and the build.
- You need Go **1.25+**. On Windows, run `build.sh` / `package.sh` from **Git Bash**.
- Run the existing checks first to make sure your environment is healthy:

```bash
gofmt -l .            # should print nothing
go vet ./...
go test ./...
./build.sh
```

Optional checks:

```bash
go test -tags e2e ./internal/e2e/   # end-to-end: real build, real process, real token
./scripts/e2e-plugins.sh            # official plugin smoke test
go test -race ./...                 # concurrency/data-race check (slower; CI runs it)
```

## Branch and PR rules

`main` is protected by the repository ruleset `test`:

- Deleting `main` and force-pushing to `main` are blocked.
- Every change must go through a **pull request**; merging requires **1 approval** and a **code owner review**.
- `.github/CODEOWNERS` maps `*` to `@plainfate`, so a PR needs approval from the maintainer `@plainfate`.
- The maintainer `@plainfate` has a ruleset bypass and may push to `main` directly; other collaborators with write access and external contributors must use a PR.
- Allowed merge methods: merge / squash / rebase. A new push dismisses stale approvals.
- Delete the temporary branch after merging.

### Recommended workflow

1. Branch from `main`, for example `git switch -c fix/xxx`.
2. Keep the change focused; do not mix unrelated refactors into one PR.
3. Run the local checks above.
4. Commit; prefer `feat(scope):` / `fix(scope):` / `docs:` / `chore:` prefixes.
5. Push the branch and open a PR. Describe what changed, why, how it was tested and which platforms are affected.
6. Wait for maintainer review; address comments and re-run the tests.
7. Delete the temporary branch after merging.

## Code and documentation conventions

- Go code must be `gofmt`-clean and pass `go vet ./...` and `go test ./...`; add tests for logic changes.
- Plugins must listen on the injected `$PLUGIN_PORT`, bind `127.0.0.1` by default, and avoid shared memory or in-process calls.
- Frontend code must use the shared theme tokens and the Chinese/English conventions; do not hard-code colours or Chinese text (see DEVELOPMENT.en.md sections 4.8 and 5.6).
- Never commit secrets, tokens, `.env`, `dist/`, `bin/`, or `internal/embed/plugins/` build artifacts (except `.keep`).
- Sync `CHANGELOG.md` for user-visible changes; keep the Chinese and English docs in sync (`README.md` / `README.en.md`, `DEVELOPMENT.md` / `DEVELOPMENT.en.md`).
- When adding an official plugin, update `ALL_PLUGINS` / `plugin_list()` in `scripts/plugins.sh` as described in DEVELOPMENT.en.md section 8, and update the README, DEVELOPMENT appendix and CHANGELOG.

## Security reports

Please do not disclose unfixed security issues in a public issue. Prefer the repository's **Security → Report a vulnerability** private report; if that entry is unavailable, contact the maintainer directly. Include reproduction steps, impact and affected versions.

## License

IotaPanel is released under the **Apache License 2.0**. Contributions are licensed under Apache-2.0 as well; retain the copyright notice and license copy.
