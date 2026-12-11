---
type: How-to
title: "Docker"
description: "How to run the phei image with every channel plugin: the config and state paths, a Compose file, own or signed plugins, Signal and building the image."
tags: [docker, image, deployment]
status: stable
timestamp: "2026-12-11T16:00:00Z"
generated: {by: "human:czeumer", at: "2026-11-28T13:17:50Z"}
sources:
  - Dockerfile
  - .github/workflows/ci.yml
---

# Docker

The image holds `phei` and every channel plugin in the repository: mail,
Matrix (with end-to-end encryption), Microsoft (Teams and Outlook),
Rocket.Chat, Signal, Slack and WhatsApp. It is built for linux/amd64 and
linux/arm64 on [distroless](https://github.com/GoogleContainerTools/distroless)
(glibc, no shell), and runs as the unprivileged `nonroot` user (uid 65532).

| Path | What |
|---|---|
| `/etc/phei/phei.yaml` | the config; mount yours here (read-only is fine) |
| `/var/lib/phei` | state: `phei.db`, and e.g. Matrix's encryption store. A volume |
| `/usr/lib/phei/plugins` | the plugins that come with the image |
| `/usr/share/doc/phei/LICENSE` | the Apache License 2.0 that phei is distributed under |
| port `7777` | MCP (`/mcp`), the web inbox and drivers' inbound endpoints |

The image starts `phei serve --config /etc/phei/phei.yaml`. phei starts only
the plugins that have a section under `drivers:`, so the others in the image
stay off.

## Config

The usual config, with paths inside the container and `listen` on all
interfaces of the container:

```yaml
listen: 0.0.0.0:7777
public_url: https://phei.example.org    # how people and channels reach it
secret: <random>                        # openssl rand -base64 32; or secret_env: PHEI_SECRET
plugin_dir: /usr/lib/phei/plugins
state_file: /var/lib/phei/phei.db

drivers:
  matrix:
    homeserver: https://matrix.example.org
    user_id: "@phei:example.org"
    access_token_env: PHEI_MATRIX_TOKEN
    encryption:
      store: /var/lib/phei/matrix.db
      pickle_key_env: PHEI_MATRIX_PICKLE_KEY

users:
  - id: alice
    token_sha256: [<sha256 of her token>]
    addresses: {matrix: "@alice:example.org"}
    routes: [{driver: inbox}, {driver: matrix}]
```

To make a token, let the image print one with its hash, and put the hash under
the user's `token_sha256`:

```sh
docker run --rm ghcr.io/dateo/phei token --print
```

Keep the token for your agents and the web inbox; phei stores only the hash.
To keep your agents from acting as you, make a second token for yourself and
put its hash under `admin_sha256`: the web inbox then takes only that one, and
the first stays your agents' ([README](../README.md#your-tokens-and-your-agents-tokens)).
phei reads the config at start, so restart the container after changing it.

Secrets that the config names with `*_env` (`access_token_env`,
`pickle_key_env`, `client_secret_env`, …) come from the container's
environment, e.g. with `--env-file`. Keep that file out of the repository and
readable only by you.

## Run

```sh
docker run -d --name phei --restart unless-stopped -p 7777:7777 \
  -v ./phei.yaml:/etc/phei/phei.yaml:ro \
  -v phei-data:/var/lib/phei \
  --env-file ./secrets.env \
  ghcr.io/dateo/phei:latest
```

or with Compose:

```yaml
services:
  phei:
    image: ghcr.io/dateo/phei:latest
    restart: unless-stopped
    ports: ["7777:7777"]
    env_file: secrets.env
    volumes:
      - ./phei.yaml:/etc/phei/phei.yaml:ro
      - phei-data:/var/lib/phei
volumes:
  phei-data:
```

phei stops cleanly on `docker stop`: open questions and runs are in the state
file and survive the restart.

Put phei behind a reverse proxy with TLS when people or channels reach it from
outside, and set `public_url` to that address: answer links use it, and so do
channels that call phei (Teams, WhatsApp).

## Own or signed plugins

To use other plugins, or with `plugin_keys` (only signed plugins start), mount
a plugin directory and point `plugin_dir` at it:

```sh
-v ./plugins:/etc/phei/plugins:ro    # with plugin_dir: /etc/phei/plugins
```

phei hot-reloads plugins from the mounted directory as it does outside Docker.

## Signal

The Signal plugin talks to a `signal-cli` daemon, which isn't in the image. Run
it as its own container and point the plugin at it; see
[signal.md](signal.md).

## Building

```sh
docker build -t phei --build-arg VERSION=1.2.3 .
docker buildx build --platform linux/amd64,linux/arm64 -t phei .
```

The build stage cross-compiles on the build machine, so a multi-platform build
needs no emulation. The Matrix plugin needs cgo (SQLite for its encryption
keys); for another architecture the build installs that architecture's gcc.

On GitHub, `.github/workflows/ci.yml` builds the image once `go vet` and the
tests pass, and pushes it to `ghcr.io/dateo/phei` for `main` and version
tags.

# Citations

1. `Dockerfile`: the build and the distroless final stage.
2. `.github/workflows/ci.yml`: the multi-platform build and the push to ghcr.io.
