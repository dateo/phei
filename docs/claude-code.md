---
type: Feature
title: "Claude Code"
description: "The phei plugin for Claude Code: its MCP tools and the hooks that report turns, hand over messages, stop Claude and ask permission prompts through phei."
tags: [claude-code, plugin, hooks, mcp]
status: stable
timestamp: "2026-12-11T16:00:00Z"
generated: {by: "human:czeumer", at: "2026-11-28T13:17:50Z"}
sources:
  - .claude-plugin/marketplace.json
  - claude-plugin/hooks/hooks.json
  - internal/hooks/claudecode.go
  - internal/cli/hook.go
---

# Claude Code

Any agent can use phei over MCP. For Claude Code, phei also comes as a
**plugin**. It adds phei's MCP tools and **hooks**, which act at fixed points of
Claude's work, whatever the model decides to call:

| When | phei… |
|---|---|
| you send a prompt | reports the turn as a run, named after the prompt, and tells Claude the run's id for its progress reports |
| before each tool call | hands Claude the messages you sent through phei. After **Stop**, it turns every further tool call away until Claude ends its turn |
| you ask for the status | answers for Claude right away: how long it has worked, how many tool calls, what it is doing now |
| Claude asks for permission | asks you through phei too (👍 / 👎 on your phone, or the inbox), unless your question mode is `local`. The first answer wins: at the terminal or through phei |
| Claude asks you a question (`AskUserQuestion`) | asks it through phei too, under the same rule: one question with one answer as a choice, several questions or several answers as a form. Your answer reaches Claude as if you had picked it at the terminal |
| a tool has run | withdraws a question you answered at the terminal |
| Claude finishes | ends the run with Claude's last message. While you are **away**, it waits for your reply first: a prompt has Claude go on in the same run |
| the session ends | ends what is still running. A session that sends hook events again afterwards (`claude --resume`, or another process of the same session) counts as running again; a team it was in has to take it back (the Teams page, or the leader) |

MCP alone can't do this: an agent only hears from phei when it calls phei, so
a stop could wait until its next phei call, and permission prompts and
finished turns need someone at the terminal.

## Away or at the terminal

Your **question mode** decides whether hooks wait for you:

| Mode | Permission prompts | A finished turn |
|---|---|---|
| `phei` (away) | phei asks you (urgency high); your answer allows or denies. No answer in time: the terminal asks as usual | waits for your reply; a prompt continues the turn, a stop or no reply ends it |
| `mirror` (default) | the terminal and phei ask (urgency normal); the first answer wins | the run ends |
| `local` | the terminal asks; the run says Claude waits there | the run ends |

When you allow at the terminal, phei learns it from the session's next event
(the tool ran, the turn stopped, a new prompt) and withdraws its question.
When you deny there, Claude Code interrupts the turn and ends the waiting hook,
which withdraws the question as well.

In `mirror`, permission questions reach your routes like any question. To keep
your phone quiet while you're at the terminal, route it with
`min_urgency: high`, which only away-mode prompts reach, or with `after:`
(say `2m`), which a prompt you answered at the terminal never reaches.

Prompts, status requests and stop reach Claude in every mode. Switch with
`phei settings question-mode phei` before you leave and `… mirror` when you're
back, or in the web inbox. Hooks follow a change at once; MCP instructions
follow it in sessions started afterwards.

On Matrix, replying to a waiting turn is a message in the run's thread, or
straight into the DM when it's the only run (see
[matrix.md](matrix.md#talking-to-agents)). In the web inbox, use **Prompt…** on
the run.

## Install

1. **`phei` on your `PATH`**: the hooks run `phei hook`.

   ```sh
   go install github.com/dateo/phei@latest
   ```

2. **The plugin**, from this repository's marketplace:

   ```sh
   claude plugin marketplace add https://github.com/dateo/phei.git
   claude plugin install phei@phei
   ```

   or from a checkout: `claude plugin marketplace add ./phei`. Claude Code asks
   for phei's URL (default `http://127.0.0.1:7777`) and your token (from
   `phei token` or the web inbox). The token goes into your system's credential
   store, not into `settings.json`. Give each Claude Code its own token, and not
   an admin token (`admin_sha256`): a hook session belongs to the token that
   opened it, and an agent's token cannot answer questions or prompt other
   agents in your name ([README](../README.md#your-tokens-and-your-agents-tokens)).

3. If you added phei with `claude mcp add` before, remove that entry
   (`claude mcp remove phei`). The plugin brings its own, and two would offer
   every tool twice.

To try the plugin without installing it: `claude --plugin-dir ./claude-plugin`,
with `PHEI_URL` and `PHEI_TOKEN` in the environment for the hooks.

## Details

- **Endpoint.** `phei hook` posts each event as it comes to
  `POST /api/hooks/claude-code` with your token, and prints phei's answer for
  Claude Code. The logic lives in phei (`internal/hooks`), so the plugin only
  changes when hook events do.
- **phei down?** `phei hook` never fails a hook. Without phei, Claude Code works
  as if the plugin weren't there; the reason goes to stderr, which Claude Code's
  debug log shows (`claude --debug hooks`).
- **Waiting.** Permission prompts and finished turns wait up to 55 minutes
  (`phei hook --wait`), within the hooks' one-hour timeout. Claude Code shows
  "phei" in the spinner meanwhile.
- **Sessions.** Each Claude Code session is a phei session `cc-<session id>`
  of agent `claude-code`, or of the name in `$PHEI_AGENT` (letters, digits,
  `.`, `_`, `-`, up to 64), so several Claude Codes of yours, e.g. one per
  container, can be told apart in the inbox and in teams. Claude's own MCP
  connection is a second session of yours, of the same name: the plugin sends
  `$PHEI_AGENT` as the header `X-Phei-Agent` (without it, the session is named
  after the client, e.g. `claude-code 2.1.311`). It can report on the turn's
  run, because any session of yours can.
- **Privacy.** The run's title is the first line of your prompt, and a waiting
  turn shows Claude's last message: both go to your channels. Permission
  questions show the command or file, and are marked sensitive: channels that
  aren't secure get only the link to phei.
- **Who may answer.** As for every question: only the person the session
  belongs to, from a channel address phei knows for them or logged in to phei.
- **Teams.** In a team ([agent-teams.md](agent-teams.md)), the hooks also hand
  Claude its peers' messages (marked as theirs, not yours), enforce the team
  leader's stop, report usage limits (`StopFailure`) and context compactions
  (`PreCompact`), and join a session started with `$PHEI_TEAM` to that team.
- **Limits.** Claude Code continues a turn from a Stop hook at most eight times
  in a row without a tool call in between (`CLAUDE_CODE_STOP_HOOK_BLOCK_CAP`).
  Plan approval keeps its own dialog in the terminal. A free-text answer
  ("Type something" in Claude's question dialog) is only possible there.
  A turn waiting on background work (a shell, a subagent) stays active until
  Claude stops again.

# Citations

1. `.claude-plugin/marketplace.json`: the plugin marketplace entry.
2. `claude-plugin/hooks/hooks.json`: the hooks Claude Code calls.
3. `internal/hooks/claudecode.go`: what each hook does.
4. `internal/cli/hook.go`: the `phei hook` command the hooks run.
