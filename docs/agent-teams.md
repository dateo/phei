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
in question mode `phei`.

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

- answers it with `team_question answer`, only what it knows for sure; the answer
  shows as "answered by … (team leader) via team" to the asking agent and in
  your inbox;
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

## Limits

- A Claude Code session waiting at its prompt can't be pushed into: it gets
  messages and tasks with its next turn. To have agents pick up work on their
  own, use workers.
- Teams and tasks survive phei restarts; what phei knows about pressure and
  activity is rebuilt as agents report again.
- Loops: an agent continues a finished turn for messages from peers at most
  eight times in a row in Claude Code; keep messages for things that matter.
