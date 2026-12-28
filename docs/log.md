# Documentation update log

## 2026-12-28

* **New**: [Agent teams](agent-teams.md#tasks-for-the-leader): `POST /api/teams/tasks/{id}/start` has phei start a session on an agent for an open task nobody took.
* **New**: [Agent teams](agent-teams.md#tasks-for-the-leader): `POST /api/teams/{team}/tasks` gives a standing team's leader a task from the human. With no leader session, phei starts the leader agent for it, which takes the lead. Tasks the leader hands out meanwhile carry it as `parent`, and the human gets a report when it ends.
* **New**: [Agent teams](agent-teams.md#playbooks): saving a playbook can carry a `note`. phei tells the leader of every team on the playbook what changed and why.
* **New**: [Agent teams](agent-teams.md#playbooks): playbook rules can carry a `trial`, which runs every n-th matching task on another tier, counted over all teams on the playbook. `POST /api/teams/tasks/{id}/move` hands an unfinished spawned task to another agent of its role and stops a session already working on it. Tasks carry `trial`, `movedFrom` and `movedTo`.
* **New**: [Agent teams](agent-teams.md#playbooks): playbooks now act on spawns.
  * A spec can name its `kind` and `risk`. `team_spawn` without an agent or tier lets the role pick an agent with a free seat and the rules pick the tier, and the task records its `role` and `rule`.
  * A failed spawned task is spawned again one tier up the escalation path. So is a task rejected by the review role, or one whose check fails when it is run again.
  * A `review: true` role reviews every done task (`reviewOf`, `reviewState`).
  * Teams follow their playbook's latest version.

* **New**: [Agent teams](agent-teams.md#playbooks): playbooks. You keep team descriptions by role (agents, tier, seats), with rules that propose a tier from a task's kind, risk and size, and an escalation path. Each save is a new version, and the last 20 are kept. `GET/POST /api/teams/playbooks`, `GET/PUT/DELETE /api/teams/playbooks/{id}` (PUT answers 409 over a newer version), and `POST /api/teams` `{"name", "playbook"}` starts a standing team from one, which keeps a copy of it.
* **New**: [Agent teams](agent-teams.md): checks run again. `POST /api/teams/tasks/{id}/check` (admin) records what running a done task's `done_when` again gave (`pass`, `fail`, `error`, `not_runnable`, with command, commit, exit code and the end of the output) as the task's `check`; a failed check tells the delegator.
* **New**: [Agent teams](agent-teams.md#history-for-measuring-a-team): history for measuring a team. Tasks have `takenAt` and `finishedAt`, teams `leaderTerms` (who led when, and how each term began), and questions held for a leader a `hold` that says how it ended (answered, forwarded, timeout, restart, unreachable). All in `GET /api/teams`.

## 2026-12-12

* **New**: README: `POST /api/reports` sends the user a finished notice (one notification, as at a run's end) under the session `phei-report-<source>`, for services such as marathon's weekly token summary. Admin only.
* **New**: [Agent teams](agent-teams.md): A/B comparisons. `team_spawn` takes `compare_tiers` (2 or 3 different tiers): the same task starts once per tier with the same check (`done_when` required), the tasks share a `compare` id and the answer lists them in `tasks`.
* **New**: [Agent teams](agent-teams.md): circuit breakers. A task stops when its sessions' context was compacted 3 times or one command failed 4 times, with or without a budget: the delegator is told and the human asked. `POST /api/teams/tasks/{id}/usage` takes `compactions` and `failing`; `team_task resume` lets the task go on.
* **New**: [Agent teams](agent-teams.md): token budgets for tasks. `team_task delegate` and `team_spawn` take a `budget`; `POST /api/teams/tasks/{id}/usage` records what a task used, warns its delegator at 80 % and stops it at 100 %, asking the human to raise the budget, cancel the task or leave it to the leader. `team_task budget` and `POST /api/teams/tasks/{id}/budget` raise it.
* **New**: [Agent teams](agent-teams.md): structured handoffs. `team_task delegate` and `team_spawn` take a `spec` (goal, scope, constraints, done_when, inputs), `team_task done` and `failed` a `report` (summary, branch, commit, changed, verified, evidence, open_questions); a task with a spec is done only with the check that was run. `POST /api/teams/tasks/{id}/complete` takes `report` too.
* **New**: [Agent teams](agent-teams.md): `team_spawn` takes a model `tier` (`small`, `default`, `large`) and `escalated_from`, the failed task a new one tries again one tier up. phei passes the tier to the spawner, keeps both on the task and names the tier in the approval question.

## 2026-12-11

* **Update**: README: with `admin_sha256` set, only a human credential (an admin token, an inbox login with one, OIDC) reads the inbox and events, reads and answers questions, sends messages to sessions, and manages tokens and settings; agent tokens get `403`. `/api/login` takes only admin tokens from such users. Inbox logins made before this change end once. `phei serve` warns about users without `admin_sha256`.
* **Update**: README, [Claude Code](claude-code.md): a Claude Code hook session belongs to the token that opened it; give each agent its own token.
* **Update**: README: limits on a question's size (prompt 32 KiB, schema 64 KiB, surface 256 KiB, 50 options of 1 KiB) and on undelivered messages (100 per session); every response carries a Content-Security-Policy, `X-Frame-Options`, `nosniff` and `no-referrer`.
* **Update**: [Agent teams](agent-teams.md): who acts as the human, and that `from_human` messages come only from the human's own credentials.
* **Update**: [Docker](docker.md): a second token under `admin_sha256` for yourself.
* **Update**: README: plugins get only the base variables (`PATH`, `HOME`, certificates, proxies, …) and those their config names in `*_env` keys, not phei's whole environment; drivers must take environment names from their config. Answers may name only the plugin's own channels as `Channel` and `IdentityKey`. The echo example needs `secret_env` and is no longer in `phei.example.yaml`. The `log` driver writes `[sensitive]` for sensitive questions.
* **Update**: [Mail](mail.md): only the topmost `Authentication-Results` header counts, with `dmarc=pass` for the `From` domain; a warning without `trusted_authserv_id`.
* **Update**: [Web Push](webpush.md): only public addresses and no redirects; `HTTPS_PROXY`/`NO_PROXY` are honoured; a browser moves to another user only with its keys; refusals carry no body.
* **Update**: [Teams and Outlook](microsoft.md): only `msteams` and `outlook` activities of the configured tenant; links in agent text are broken.
* **Update**: [Matrix](matrix.md): unencrypted events in encrypted rooms are ignored. [Matrix](matrix.md), [Slack](slack.md), [Rocket.Chat](rocketchat.md): a reply counts for phei's own (last) marker. [Rocket.Chat](rocketchat.md): agent links are broken; renamed usernames.
* **Update**: Dependencies: Go 1.27.5, current Go modules and CI actions. The pages name no Go or action versions, so none changed; the [Docker](docker.md) image still builds from `golang:1.27-trixie`, which now carries Go 1.27.5.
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
