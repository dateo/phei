# Contributing to phei

Thank you for helping. Bug reports, fixes, new channel drivers, tests
against real services and documentation are all welcome.

## Reporting a bug

Open an issue with the **Bug report** template
(<https://github.com/dateo/phei/issues/new?template=bug_report.yml>). It asks
for what makes a report useful:

- `phei version` (or the image tag) and how phei runs: `phei serve`,
  `phei serve --stdio`, the Docker image;
- the channel or plugin involved, and the agent (Claude Code with or without
  the phei plugin, another MCP client);
- what happened and what you expected;
- phei's log lines around it, and the relevant part of `phei.yaml`, with
  tokens, secrets, addresses and names you do not want public removed.

Security problems are not reported in public issues: see
[SECURITY.md](SECURITY.md). They go to a private GitHub security advisory.

## Proposing a change

1. For anything larger than a fix, open an issue first and describe the
   problem and the approach; that saves work on both sides.
2. Fork the repository and work on a branch. `main` only changes through
   pull requests.
3. Build and test as the [README's Development section](README.md#development)
   shows. Before you open the pull request, these must pass:

   ```sh
   gofmt -l $(git ls-files '*.go')      # prints nothing
   go vet ./... && go vet -tags goolm ./drivers/matrix/
   go test -race ./...
   eval "$(hack/matrix-synapse.sh)" && go test -race -tags goolm ./drivers/matrix/
   ```

   New behaviour comes with tests. A channel driver is tested against a
   simulation of its service (see the `fake_test.go` and `e2e_test.go` files
   in `drivers/`).
4. Update the documentation the change affects (`README.md`, `docs/`), and
   add a line to [docs/log.md](docs/log.md) when a page changes. The pages are
   an OKF bundle; [docs/okf-types.md](docs/okf-types.md) lists the
   frontmatter they carry.
5. Open a pull request against `main`. CI (`.github/workflows/ci.yml`) must
   pass; the maintainer reviews every pull request before it is merged.

## Rules for changes

- **Commit messages**: a short subject that says what changed, then why and
  how in plain sentences.
- **No secrets** in the repository: tokens and credentials come from the
  environment or files that `.gitignore` keeps out (`.env`, `phei.yaml`,
  `phei.db`).
- **No new dependencies** without discussing them in an issue first.
- **License**: phei is licensed under the Apache License 2.0
  ([LICENSE](LICENSE)). By contributing you agree that your contribution is
  licensed under it.
