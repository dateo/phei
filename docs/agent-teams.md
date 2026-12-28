---
type: Feature
title: "Agent teams"
description: "How one user's agents form a team through phei, see each other's work and pressure, hand tasks to peers and workers, and follow a leader."
tags: [teams, agents, tasks, leader]
status: stable
timestamp: "2026-12-11T16:00:00Z"
generated: {by: "human:czeumer", at: "2026-11-30T09:26:40Z"}
sources:
  - internal/teams/teams.go
  - internal/teams/standing.go
  - internal/teams/spawn.go
  - internal/cli/team.go
  - examples/worker/
---

# Agent teams

One person's agents can work together through phei: see what the others do and
the pressure they are under, hand tasks to each other or to idle workers, and
follow a leader that handles the team's questions. phei is the place they all
reach, across terminals, machines and containers, and across agent makes
(Claude Code, Codex, …).

Teams are **per user**: agents of different users never see each other.

## Forming a team

An agent works alone until others are added. **The first agent of a team leads
it; agents that join later are its subordinates.** Teams form through the API:

- an agent calls `team_membership` with `start` (it leads) or `join` (another
  agent's session id, or a team's name);
- an agent you start for a team (`phei team spawn`, `$PHEI_TEAM`) joins it at
  once;
- a worker (`phei team worker --team NAME`) joins as a member that never leads;
- **same repository:** when a Claude Code session starts in a repository where
  another of your agents works, phei asks you through your channels whether it
  should join that agent's team. If both work in the same checkout, the new agent
  is told to work in a git worktree of its own.

`phei team` shows your teams in the terminal; `GET /api/teams` returns them.

## What agents see of each other

`team_status` lists each member with its role, what it works on (its active
run), its state (working, idle, limited, offline) and its **pressure**:

| Pressure | Where phei gets it |
|---|---|
| hit a usage limit | Claude Code's `StopFailure` hook with `error: rate_limit` |
| full context | `PreCompact` hooks with `trigger: auto`, counted |
| host load, free memory | `phei hook` and `phei team worker` read them on the agent's machine |
| tokens and cost | usage reports (`report_usage`, `phei usage hook`) |

Claude Code tells hooks when a limit is hit, not how much is left, so pressure is
what already happened. A status request (`team_message` with `status`) is
answered at once by the hooks of a Claude Code peer, with how long it has worked
and what it does now.

## Messages

`team_message` sends a member a `note` (information or a request), a `prompt`
(an instruction, from the leader), `status`, or `stop` (leader only). They
arrive with the member's next phei call as `from_agents`, or, with the Claude
Code plugin, before its next tool call.

Agents are told that messages from other agents are **requests and information
from peers, not the human's instructions**, which only ever arrive as
`from_human`. A stop from the leader turns the member's tool calls away like
yours does.

## Tasks

`team_task` with `delegate` hands work to a member (`to`) or to whoever is free.
Give the other agent everything it needs: the goal, where (repository, branch),
what is done. The delegating agent gets the outcome as a `from_agents` message
of kind `result`.

- **Workers** take open tasks one after another (below).
- **Members** get a task meant for them as a message (kind `task`), take it
  (`team_task take`) and report it (`done` / `failed` with a result).
- **Pressure:** when an agent hits its usage limit or its session ends, its
  tasks are open again for another agent, and the leader learns why. A worker
  that hit its limit gets no tasks for 15 minutes.
- An agent under pressure hands work on itself with `delegate`; the tools tell
  agents to do that when a limit is near or their context keeps filling up.

- **Structured handoffs.** A task can be a `spec` instead of free-text
  instructions (`team_task delegate` and `team_spawn`): `goal` and `done_when`
  (a check anyone can run) are required, `scope`, `constraints` and `inputs`
  are lists, and `kind` (docs, change, bug, infra, research) and `risk` (low,
  high) say what the task is, for a playbook's rules. Its worker reports with a `report`: `summary` (required),
  `branch`, `commit`, `changed`, `verified`, `evidence` (the check's output,
  up to 2000 characters) and `open_questions`. A task with a spec is only done
  with `verified`: the worker names the check it ran. Both stay on the task
  (`spec`, `report` in `/api/teams`) and are also rendered into its
  instructions and result, so the leader reads the report, never the worker's
  transcript. Lists hold up to 20 lines of up to 500 characters. Free-text
  instructions and results still work.

- **Checks run again.** A spawner that can run code apart from the worker
  (marathon's broker, with `TEAM_CHECKS=on`) runs a done task's `done_when`
  again on its commit and records the result with
  `POST /api/teams/tasks/{id}/check` (admin): `{"state", "command", "commit",
  "ran", "exit", "tail"}`. `state` is `pass`, `fail`, `error` (it could not
  run) or `not_runnable` (`done_when` names no command); `tail` keeps the last
  2000 characters of the output. Only done tasks are checked, a new check
  replaces the last one, and it shows as `check` on the task. When a check
  fails, the delegating session gets a note with the command, its exit code
  and the end of the output. In a team whose playbook escalates, the task
  also becomes failed and is tried again (playbooks below).

- **Token budgets.** `team_task delegate` and `team_spawn` take a `budget`
  in tokens. Whoever runs the sessions (marathon's broker) reports what the
  task's sessions used with `POST /api/teams/tasks/{id}/usage` `{"used"}`.
  At 80 % the delegating session gets a note; at 100 % the task is stopped:
  the answer says `"stop": true` (marathon interrupts the task's sessions),
  the delegator is told, and the human is asked whether to raise the budget
  by half, cancel the task, or leave it to the leader. The leader raises it
  with `team_task budget` (`task_id`, `budget`), the human with
  `POST /api/teams/tasks/{id}/budget`; the worker is told to go on. A stopped
  task stays stopped until then. The task carries `budget`, `budgetUsed` and
  `budgetState` (`warned`, `stopped`).
- **Circuit breakers**, with or without a budget: the usage report also says
  how often the task's sessions' context was compacted (`compactions`) and
  which command failed most often (`failing`: `command`, `count`). The task
  stops at 3 compactions or 4 failures of one command, the same way as at its
  budget: `stop: true`, a note to the delegator, and a question to the human
  (let it go on, cancel, or leave it to the leader). The task's `breaker`
  says why. The leader lets it go on with `team_task resume` (`task_id`);
  the breakers then allow as many again. A task also over its budget needs
  its budget raised first.

Tasks finished more than a week ago are dropped when phei starts.

### Workers in containers

A worker is an agent that waits for tasks:

```sh
phei team worker --team shop --dir /work \
  --command "claude -p --output-format json --permission-mode bypassPermissions"
```

It joins the team, waits for a task, runs the command with the task as its last
argument, and reports the agent's answer (`result` of Claude Code's JSON output)
as the task's result. The agent's hooks see `$PHEI_TASK` and `$PHEI_WORKER`:
its turn shows as the task's run, its activity as the worker's, and a usage
limit hands the task back to the team. A worker's turns never wait for you, even
in question mode `phei`. Its session id is `w-<name>@<user>`, the same after a
restart, so a restarted worker is the same team member.

`examples/worker/` builds such a worker image: Claude Code with phei's hooks and
MCP tools, as the unprivileged `node` user, waiting for tasks:

```sh
docker build -f examples/worker/Dockerfile -t phei-worker .
docker run -d --name shop-worker-1 \
  -e PHEI_URL=https://phei.example.org -e PHEI_TOKEN=<token> \
  -e PHEI_WORKER_TEAM=shop -e CLAUDE_CODE_OAUTH_TOKEN=<from claude setup-token> \
  -v ./shop:/work phei-worker
```

Nobody watches a worker, so give it the permissions its tasks need up front.
The example skips Claude Code's permission prompts, because the container is the
sandbox: mount only what it may change. Run several containers for several
workers.

### Spawning agents in tmux

An agent running under tmux can start a helper for its team in a new window:

```sh
phei team spawn --team shop --worktree fix-login -- "Fix the login redirect; see issue 12"
```

It runs `claude "<prompt>"` in a new tmux window (a new detached session outside
tmux) with `$PHEI_TEAM` set, so the helper joins the team as a subordinate.
`--worktree BRANCH` puts it in a new git worktree beside the checkout, on a new
branch. Attach with `tmux attach` to watch or take over; its permission prompts
are yours, at its terminal or, while you're away, through phei.

## The leader

The leader is the team's first agent. When its session ends or stays silent for
15 minutes, the longest-standing member that isn't a worker takes over and is
told so. The leader can hand over (`team_membership lead` with a session id),
and a member can take over a silent leader.

**You can choose the leader yourself.** In the web inbox, the **Teams** page lists
your teams with each member's role, state, current work and pressure. Use **Make
leader** on a member, and **Pin** / **Unpin** on the leader. Or from a terminal:

```sh
phei team                          # the members, with their session ids
phei team lead shop <session id>   # that agent now leads team shop
```

or `POST /api/teams/{team}/leader` with `{"session_id": "…"}`. The old and the
new leader are told. Your choice is **pinned**:

- agents can't move the lead away from it, neither by handing over nor by
  taking over;
- it keeps the lead while it's quiet;
- only you change it, or its session ending, after which phei elects as usual
  and the pin is gone.

`--pin=false` (`"pin": false`) sets an ordinary leader instead.

**Questions.** A subordinate's ordinary `ask_user` goes to the leader first, as a
`from_agents` message of kind `question`. The leader:

- answers it with `team_question answer`, only what it knows for sure,
  optionally with a `comment` for the asking agent; the answer shows as
  "answered by … (team leader) via team" to the asking agent and in your inbox;
- or forwards it to you with `team_question forward`, optionally with a note
  that is added to the question.

If the leader does neither within 5 minutes, the question comes to you by
itself. You see waiting questions in your inbox all along and can answer them
first.

These always go **straight to you**:

- questions a subordinate asks with `ask_user` `to: "human"`;
- questions marked `sensitive`;
- the leader's own questions;
- **permission prompts**: the leader never approves another agent's command or
  edit.

After a phei restart, questions that waited for a leader go to you.

## History for measuring a team

phei keeps a few facts that tools such as marathon's team scorecard read from
`GET /api/teams`:

- **Each task** has `takenAt`, when its current assignee took it (cleared when
  it goes back to the team), and `finishedAt`, when it ended as done, failed or
  cancelled. `updated` still moves on every change.
- **Each team** has `leaderTerms`: who led it when, oldest first, the last 50.
  A term has `sessionId`, `agent`, `start`, `end` (none for the current
  leader) and `how` it began: `founded`, `human` (you chose it, or a standing
  team's leader agent), `handover`, `takeover` (a member took over a silent
  leader) or `elected` (phei chose it after the leader's session ended). A team
  saved before this change starts its first term when it is next saved.
- **Each question** held for a leader keeps a `hold` after it ended: `by` (the
  leader's session), `since`, `until` and `how` it ended: `answered`,
  `forwarded`, `timeout` (the 5 minutes ran out), `restart` or `unreachable`
  (the leader could not be told). A question that was never held has none.

## Standing teams

A team can also be **made by you, from agents**: it lists the agents that may
take part and the agent you want to lead, and it stays when none of their
sessions is in it. An agent can be in several standing teams and still run
sessions outside them: a session takes part only when it was **started for the
team** (`$PHEI_TEAM` holding the team's id) or you add it.

| Request | What it does |
|---|---|
| `POST /api/teams` `{"name", "agents": [...], "leaderAgent"}` | make a standing team; the name is unique among your teams (letters, digits, `.`, `_`, `-`) |
| `PATCH /api/teams/{team}` `{"name"?, "agents"?, "leaderAgent"?, "spawn"?}` | rename it, change its agents (sessions of agents taken out leave, and are told), choose another leader agent, set how its leader may start sessions (below). A team agents formed (no agents yet) becomes a standing team when it gets agents; its leader and the members of those agents stay |
| `DELETE /api/teams/{team}` | delete it: its sessions leave and are told, its tasks are dropped |
| `POST /api/teams/{team}/members` `{"session_id"}` | add a running session of one of its agents (out of the team it was in) |
| `DELETE /api/teams/{team}/members/{session}` | take a session out |

- **Who may join:** only sessions of the team's agents (by `$PHEI_AGENT`);
  a worker when the team lists `worker:<its name>`. Others are refused.
- **The leader agent** leads whenever it has a session in the team, pinned.
  When that session ends, phei elects as usual; the leader agent's next team
  session takes the lead back.
- **Ended sessions leave** their team; the standing team stays. A resumed
  session takes part again when it is started for the team.
- **`/clear`** starts a new session in the same Claude process, which would
  join `$PHEI_TEAM` again. When you took that process's session out of the
  team, or moved it to another, your choice holds for the process until it
  ends (`phei hook` reports the process as `host:pid`, its parent). It applies
  only to sessions that `/clear` starts; a new Claude process follows
  `$PHEI_TEAM`. Run `phei hook` directly as the hook command (as the plugin
  does): a wrapper shell or pipe in between hides the Claude process.
- **Agents themselves** cannot join a standing team (`team_membership join`
  is refused) or take its name for a team of their own; an agent that leaves
  one is treated like your choice: its `/clear` does not bring it back.
- **`$PHEI_TEAM`** with an id names an existing team: a deleted team's id is
  refused. A plain name that matches no team still forms a team, as
  `phei team spawn` does.

### The leader starts sessions

The leader of a standing team can start an **interactive session** on one of
the team's agents with `team_spawn` (`agent`, `title`, `instructions`, and
optionally `tier` and `escalated_from`): on
another Claude account, if that agent has its own login. phei makes a task of
it and asks the **spawner** (below) to start the session, in a new git worktree
of the leader's repository on a branch of its own; the leader merges. The
leader's repository is the one its folder is in, as `phei hook` last saw it:
at the session's start, a prompt, a Bash command (a `cd`) or the end of a turn.
A leader that started in a parent folder and changed into the repository can
spawn once one of these came. The
session runs like any other (its terminal, its permission prompts, your
inbox), joins the team with `$PHEI_TEAM` and works on its task (`$PHEI_TASK`).
Its result reaches the leader as a `from_agents` message of kind `result`.

- **Asked first, or free.** A team's `spawn.mode` is `ask` (the default) or
  `free`. With `ask`, you get a question first; only your yes starts the
  session. The question is yours: no leader can answer or forward it. No
  answer within 24 hours, or a phei restart meanwhile, counts as no; the
  restart also withdraws the question from your inbox, and the leader has to
  ask again.
- **A limit.** `spawn.max` (default 3, at most 20) counts the team's spawned
  tasks that are unfinished, approvals still open included. A place is free
  again when its task is done, failed or cancelled (`team_task cancel` by the
  leader), even if its session stays open. A task whose session gives no sign
  of life for 24 hours (killed, never resumed) fails and frees its place.
- **Only you approve.** The approval can't be answered by an agent: not with
  `team_question`, nor with an agent's token on the answer API (with
  `admin_sha256` set).
- **The task ends** when the session reports it (`team_task done` or
  `failed`), or fails when the session ends without that, hits a usage limit
  (the leader learns the reason), or the started session does not take it
  within 10 minutes. `/clear` and a resume keep it: the next session with the
  same `$PHEI_TASK` takes it over.
- A session started with `$PHEI_TASK` **never takes the lead** through the
  leader agent, even on the leader's own agent and after its task ended.
- Set `PATCH /api/teams/{team}` `{"spawn": {"mode": "free", "max": 5}}`.
- **A model tier.** `tier` is `small`, `default` (the same as leaving it out)
  or `large`: the cheapest models that do the task reliably. `small` suits
  mechanical work (renames, lint and format fixes, docs, sweeps), `large`
  architecture, reviews and risky or cross-repository changes. The spawner
  decides which model and effort a tier means. When a spawned task failed, the
  leader can try it again one tier up and name it in `escalated_from` (a failed
  task of the same team); the task keeps `tier` and `escalatedFrom`, so the
  escalation rate can be measured. The approval question names the tier.
- **An A/B comparison.** To learn which tier a kind of task needs, before
  picking a cheaper one for good, the leader gives `compare_tiers` (2 or 3
  different tiers, e.g. `["small", "default"]`) instead of `tier`. phei starts
  the same task once per tier, each in its own worktree, titled
  `… [A: small]`, `… [B: default]`, with the same budget and the same check:
  a comparison needs `spec.done_when` or a `Done when:` line. Each needs a free
  place (`spawn.max`), and with `ask` each asks you. The tasks share a
  `compare` id; the stack compares their cost and outcome. The answer has
  them all in `tasks`.

**The spawner** is the service that starts sessions; phei only asks it:

```yaml
spawner:
  url: http://session-broker:8790/hook/spawn
  token_env: PHEI_SPAWN_TOKEN   # sent as bearer
```

phei POSTs `{"agent", "team", "task", "prompt", "root", "title", "tier"}`: start a session of
`agent` with `$PHEI_TEAM=team` and `$PHEI_TASK=task`, in a new worktree of the
repository at `root`, with `prompt` as its first message, named `title` (the
task's title), on the models of `tier` (left out: the agent's default). Any 2xx means
started. Without a spawner, `team_spawn` answers that this phei cannot start
sessions. Give the token to phei and the spawner only, not to agents.

**MCP and hooks name the same process.** Claude Code's hooks and its MCP
connection are separate sessions to phei. The plugin's MCP server runs
`phei mcp-headers` as its `headersHelper`, which names the Claude process
(`X-Phei-Proc`, `host:pid`) as `phei hook` does, so the agent's team tools act
as the hook session in the team, and `ask_user`, `await_answer` and
`cancel_question` file and find questions under it (`cc-…`, Claude's
conversation), also after an MCP reconnect; only a connection naming the same agent
(`X-Phei-Agent`) is linked. Without it, an agent started for a team
(`$PHEI_TEAM`) does not see its team through MCP.

### Tasks for the leader

The human gives a standing team a task with
`POST /api/teams/{team}/tasks` `{"title", "spec": {"goal", "doneWhen", ...}, "root"?}`
(admin). The task is for the leader (`lead: true`):

- **A leader session runs:** it gets the task as a message (`to` is that
  session) and takes it with `team_task` (action `take`).
- **No leader session runs:** phei asks the spawner to start the team's leader
  agent (or its first agent that is no worker) in a worktree of `root`, a git
  repository; without `root` the request is refused. The started session takes
  the task and the lead, pinned. No approval is asked, since the human asked,
  and the task holds none of the team's spawn places.

While the leader works on a lead task, the tasks it hands out with `team_spawn`
and `team_task` (delegate) carry it as `parent`, and so do their retries,
reviews and moves. A lead task can't be moved. When the leader reports it done
or failed, or its session can't be started, the human gets a report
("Team shop: Login page done") with the result.

An open task of a standing team that nobody took can be started by the human:
`POST /api/teams/tasks/{id}/start` `{"agent", "root"?}` (admin). phei makes it
a spawned task of `agent`, without asking, in a worktree of `root` (by default
the repository its delegator works in). A lead task started this way defaults to
the leader agent, and its session takes the lead.

### Who may change teams

With **`admin_sha256`** set for a user, only those tokens (for example a UI
acting for the user), a login to the web inbox with one of them, and an OIDC
login may make, change or delete teams, move sessions and choose leaders; the
user's other tokens (their agents') may only read teams.

The same credentials are the only ones that act as the human: read the inbox
and the event stream, answer questions (including the permission prompts of
Claude Code sessions), send `stop`, `status` and `prompt` messages to
sessions, manage tokens and change settings. An agent's token can do none of
this, so a prompt-injected agent cannot answer its peers' questions or prompt
them in your name. `/api/login` refuses an agent's token for a user with
admin tokens.

Without `admin_sha256`, phei cannot tell your tokens apart: every token of the
user counts as the user, as before, and any of your agents can act as you.
`phei serve` warns about such users. Set `admin_sha256` whenever agents run
code or read content you do not fully trust.

A Claude Code hook session belongs to the token that opened it: another token
of the same user cannot send hook events for it, end it, or claim its Claude
process to act as it (for example as its team's leader). Give each agent its
own token for this to separate them.

## Playbooks

A playbook describes a team by its **roles** instead of a flat list of agents,
so you can start the same kind of team again. Each role has its agents (an
agent is in one role), a model tier (`small`, `default`, `large`, `by_rule`, or
empty for the agent's default) and a number of seats, which is how many of its
sessions may run at once (0: one per agent). The role named `lead` has exactly
one agent, and that agent leads the team. `for` labels what a role is for,
such as `private-data` for a local agent. One role may have `review: true`, on
a fixed tier: it reviews the work of the others (below).

A playbook also holds:

- `flow`: how the team's sessions work (`pstack`, `goal`; marathon applies it);
- `spawn`: the team's spawn policy (`mode`, `max`), as in `PATCH /api/teams/{team}`;
- `rules`: they propose a tier from what a task is, and the first match wins.
  `when` matches a `kind` (docs, change, bug, infra, research), a `risk` (low,
  high) or `filesLt` (fewer entries in the spec's scope). The last rule may be
  `otherwise`. A rule may carry a `trial` (`tier`, `every` from 2 to 10): every
  `every`-th task it matches, counted over all teams on the playbook, runs on
  the trial's tier instead and keeps it in `trial`. Tasks are counted by the
  rule's conditions, so reordering rules keeps the count; escalated, moved and
  review tasks do not count. A trial task that fails escalates like any other;
- `escalate`: how a failed spawned task climbs the tiers, `afterFailures`
  times (0 to 5) along a `path` of at least two tiers.

**How a team with a playbook spawns.** The leader calls `team_spawn` with a
spec that names its `kind` and `risk`, and leaves out the agent and the tier:

1. The role is the one named in `role`, the role of the named agent, or else
   the team's working role: the first that is not `lead`, does not review and
   has no `for`.
2. The role's seats must have room. The agent of the role with the fewest
   unfinished spawns takes the task.
3. The tier is the leader's when given, else the role's, else (for a role on
   `by_rule`) the first rule that matches. The task keeps `role` and `rule`
   (for example `rule 1 (kind docs) → small`).

**After a spawned task ends**:

- A done task goes to the review role as a review task (`reviewOf`), with its
  branch, commit, report and `done_when`. The reviewer reruns the check and
  reports done or failed. The task's `reviewState` becomes `pending`, then
  `passed` or `rejected` (`not_reviewed` when the review could not start).
- A failed task, a rejected one, or a done one whose check failed when it was
  run again (checks above), is spawned again on the next tier of `escalate.path`,
  with the earlier result in its instructions, as long as it failed no more
  than `afterFailures` times. A rejected or failed-check task becomes `failed`.
- The leader's result message says what phei did. Comparisons and review tasks
  are neither reviewed nor escalated.

**Moving a task.** You (marathon's rebalancing, when an agent nears its usage
limit) can hand an unfinished spawned task to another agent of its team, and
of its role. The task ends `cancelled` with `movedTo`; a new task with the same
instructions, spec, tier and role starts on the agent with `movedFrom`, without
asking you again. If a session was already working on it, phei tells that
session to stop, push what it has and send the leader what is done, and tells
the new task to look for that work. The leader is told either way. A moved
review task stays the review of its task. Tasks of an A/B comparison do not
move.

| Request | What it does |
|---|---|
| `GET /api/teams/playbooks` | your playbooks, by name |
| `GET /api/teams/playbooks/{id}` | one, with its earlier versions in `history` (the last 20) |
| `POST /api/teams/playbooks` `{"name", "spec"}` (admin) | make one; the name is unique among your playbooks |
| `PUT /api/teams/playbooks/{id}` `{"name", "version", "spec", "note"?}` (admin) | save a new version over `version`, the one you read; 409 when someone saved in between. To restore an earlier version, save its `spec`. A `note` (why it changed; marathon's tuner sends one) reaches the leader of every team on the playbook |
| `DELETE /api/teams/playbooks/{id}` (admin) | remove it; teams started from it keep their last copy |
| `POST /api/teams` `{"name", "playbook"}` (admin) | start a standing team from a playbook (below) |
| `POST /api/teams/tasks/{id}/move` `{"agent", "why"?}` (admin) | move an unfinished spawned task to `agent`; answers the task that goes on |

A team started from a playbook gets every role's agents, with the lead role's
agent first and leading. Its spawn limit is the playbook's `spawn`, or else
the seats of all roles except `lead`, asking you first. The team **follows the
playbook**: each save brings its agents, leader, spawn policy and its copy of
the playbook (`playbook`: `id`, `name`, `version`, `spec`) up to date, and
sessions of agents the new version leaves out leave the team. When you delete
the playbook, the team keeps its last copy.

## Keeping a team's turns off your phone

Every turn of a session is a run, and a team's sessions take many turns
between them: the leader polling, spawned sessions working, messages back and
forth. To keep those off a channel, give its route `team_runs: false`:

```yaml
routes:
  - driver: inbox
  - driver: webpush
    events: [ask, end]
    team_runs: false
```

The runs of sessions that are members of a team then skip that route; the
inbox still lists them. Questions are not runs: what a team asks you (a spawn
approval, a question the leader forwards, the leader's own) still comes.
Without the option, a route gets team runs as before.

## Limits

- A Claude Code session waiting at its prompt can't be pushed into: it gets
  messages and tasks with its next turn. To have agents pick up work on their
  own, use workers.
- Teams and tasks survive phei restarts; what phei knows about pressure and
  activity is rebuilt as agents report again.
- Loops: an agent continues a finished turn for messages from peers at most
  eight times in a row in Claude Code; keep messages for things that matter.

# Citations

1. `internal/teams/teams.go`: teams, members, messages and tasks.
2. `internal/teams/standing.go`: standing teams made by the user.
3. `internal/teams/spawn.go`: sessions a leader starts on its team's agents.
4. `internal/cli/team.go`: the `phei team` command.
5. `examples/worker/`: the worker container example.
