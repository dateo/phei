# Documentation update log

## 2026-12-11

* **Update**: README: plugins get only the base variables (`PATH`, `HOME`, certificates, proxies, …) and those their config names in `*_env` keys, not phei's whole environment; drivers must take environment names from their config. Answers may name only the plugin's own channels as `Channel` and `IdentityKey`. The echo example needs `secret_env` and is no longer in `phei.example.yaml`. The `log` driver writes `[sensitive]` for sensitive questions.
* **Update**: [Mail](mail.md): only the topmost `Authentication-Results` header counts, with `dmarc=pass` for the `From` domain; a warning without `trusted_authserv_id`.
* **Update**: [Web Push](webpush.md): only public addresses and no redirects; `HTTPS_PROXY`/`NO_PROXY` are honoured; a browser moves to another user only with its keys; refusals carry no body.
* **Update**: [Teams and Outlook](microsoft.md): only `msteams` and `outlook` activities of the configured tenant; links in agent text are broken.
* **Update**: [Matrix](matrix.md): unencrypted events in encrypted rooms are ignored. [Matrix](matrix.md), [Slack](slack.md), [Rocket.Chat](rocketchat.md): a reply counts for phei's own (last) marker. [Rocket.Chat](rocketchat.md): agent links are broken; renamed usernames.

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
