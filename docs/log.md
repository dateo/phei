# Documentation update log

## 2026-12-11

* **Update**: README: with `admin_sha256` set, only a human credential (an admin token, an inbox login with one, OIDC) reads the inbox and events, reads and answers questions, sends messages to sessions, and manages tokens and settings; agent tokens get `403`. `/api/login` takes only admin tokens from such users. Inbox logins made before this change end once. `phei serve` warns about users without `admin_sha256`.
* **Update**: README, [Claude Code](claude-code.md): a Claude Code hook session belongs to the token that opened it; give each agent its own token.
* **Update**: README: limits on a question's size (prompt 32 KiB, schema 64 KiB, surface 256 KiB, 50 options of 1 KiB) and on undelivered messages (100 per session); every response carries a Content-Security-Policy, `X-Frame-Options`, `nosniff` and `no-referrer`.
* **Update**: [Agent teams](agent-teams.md): who acts as the human, and that `from_human` messages come only from the human's own credentials.
* **Update**: [Docker](docker.md): a second token under `admin_sha256` for yourself.
* **Update**: README: an MCP session belongs to the token that started it; another token of the same user gets `403`, and only that token revives it after a restart. Sessions recorded before this change are not revived once.
* **Update**: [Rocket.Chat](rocketchat.md): an address may be `id:<user id>`, which a username change cannot take over; recommended over the username.
* **Update**: [Agent teams](agent-teams.md): a worker's session id is `w-<name>@<user>` (was `w-<user>-<name>`, which two users could share); workers join as new members once after the update.
* **Update**: README, `phei.example.yaml`: `oidc.require_verified_email` takes only logins whose ID token says `email_verified: true`; recommended for Google and Keycloak.
* **Update**: README, `phei.example.yaml`, [Docker](docker.md): `secret_env` reads the secret from an environment variable instead of the file.

## 2026-12-09

* **Update**: [Agent teams](agent-teams.md): `PATCH /api/teams/{team}` with agents makes a team agents formed a standing team, keeping its leader; before, only standing teams could be changed, so a team a lead session formed could not get agents.

## 2026-12-08

* **New**: README: `POST /api/sessions/{session}/questions`, `GET /api/questions/{id}` and `DELETE /api/questions/{id}`: a client such as marathon asks for a session and follows the question; questions carry a `source`.
* **Update**: README: an answer can carry a `comment` (up to 2000 characters) that `ask_user` and `await_answer` return to the agent.
* **Update**: [Agent teams](agent-teams.md): `team_question answer` takes an optional `comment` for the asking agent.
* **Update**: [Agent teams](agent-teams.md): `ask_user`, `await_answer` and `cancel_question` act as the hook session of the same Claude process, like the team tools, so a question belongs to Claude's conversation (`cc-…`). Before, they used the MCP connection's own session, and a question asked after an MCP reconnect had no conversation.

## 2026-12-07

* **Update**: [Agent teams](agent-teams.md): the spawn request carries the task's title, so the spawner can name the session after it.
* **Update**: [Agent teams](agent-teams.md): a route with `team_runs: false` leaves out the runs (turns) of team sessions, so a phone gets the team's questions but not every turn.
* **Update**: [Agent teams](agent-teams.md): a phei restart withdraws the spawn approvals it failed. Before, they stayed in the inbox, and a yes started nothing.

## 2026-12-06

* **Update**: [Agent teams](agent-teams.md): which repository `team_spawn` uses. `phei hook` now looks it up after a Bash command and at the end of a turn too, not only at the session's start and on a prompt, so a leader that changed into the repository (in a `/goal` turn without a prompt, or after a phei restart) can spawn.

* **Update**: [Claude Code](claude-code.md): a session that sends hook events after its `SessionEnd` (`claude --resume`, or another process of the same session) counts as running again. Before, it stayed closed for good, so it could not be added back to a team ("no running agent session").

## 2026-12-03

* **Update**: Set up `docs/` as an OKF bundle: frontmatter with `sources` and `# Citations` on all eleven pages, the [type list](okf-types.md), this log and the [index](index.md).
* **Update**: [Docker](docker.md): the image carries the licence at `/usr/share/doc/phei/LICENSE`.
* **Update**: The README's architecture sketch is a Mermaid diagram now, and its first paragraph is the one-sentence description of the GitHub page.
