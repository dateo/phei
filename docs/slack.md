---
type: Channel
title: "Slack"
description: "The Slack plugin: direct messages from the phei app with buttons, menus and forms for answers, and how to set up the app."
tags: [channel, slack, plugin]
status: stable
timestamp: "2026-12-11T17:00:00Z"
generated: {by: "human:czeumer", at: "2026-11-27T14:48:55Z"}
sources:
  - drivers/slack/driver.go
  - drivers/slack/blocks.go
  - drivers/slack/socket.go
  - cmd/phei-driver-slack/main.go
---

# Slack

The `slack` plugin (`phei-driver-slack`) sends each person direct messages from the phei app,
in its *Messages* tab:

| Question | Answered with |
|---|---|
| yes/no | **Yes** / **No** buttons |
| choice | a button per option, or a select menu for more than five |
| text | an **Answer…** button that opens a form |
| form | an **Answer…** button that opens a form with a field per schema property (text, number, select, checkbox) |

People can also **reply in the question's thread** (or straight in the DM when only one
question is open), the same way as on Rocket.Chat: `yes`/`no`, an option's number or label,
text, or `field: value` lines.

What people see:

- Run reports and settled questions are edited in place. A question's buttons give way to
  "✅ Answered by alice via teams: Production", whichever channel the answer came from.
- A form that phei refuses shows the reason inside the form.
- A click that came too late shows the clicker, and only them, who answered first.
- A reply phei takes gets a ✅; one it can't read gets the reason in the thread. A reply in a
  thread counts for the question phei's own marker at the end of the message names, whatever an
  agent wrote above it.

Events arrive over **Socket Mode**, a WebSocket the plugin opens to Slack. Slack doesn't need
to reach phei, so phei needs no public URL for Slack.

## Setup

1. **Create the app** at <https://api.slack.com/apps> → *Create New App* → *From an app
   manifest*. Pick the workspace and paste:

   ```yaml
   display_information:
     name: phei
     description: Your AI agents' questions and progress
     background_color: "#2f6fde"
   features:
     app_home:
       home_tab_enabled: false
       messages_tab_enabled: true
       messages_tab_read_only_enabled: false
     bot_user:
       display_name: phei
       always_online: true
   oauth_config:
     scopes:
       bot:
         - chat:write
         - im:write
         - im:history
         - reactions:write
   settings:
     event_subscriptions:
       bot_events:
         - message.im
     interactivity:
       is_enabled: true
     socket_mode_enabled: true
     org_deploy_enabled: false
     token_rotation_enabled: false
   ```

2. **Install it** to the workspace (*Install App*) and note the **Bot User OAuth Token**
   (`xoxb-…`).
3. **Make an app-level token** under *Basic Information → App-Level Tokens* with the scope
   `connections:write`, and note it (`xapp-…`).
4. **phei's config:**

   ```yaml
   drivers:
     slack:
       bot_token_env: PHEI_SLACK_BOT_TOKEN   # or bot_token: xoxb-…
       app_token_env: PHEI_SLACK_APP_TOKEN   # or app_token: xapp-…
   users:
     - id: alice
       addresses:
         slack: U012ABCDEF       # her member id: profile → ⋮ → Copy member ID
       routes:
         - driver: slack
   ```

5. **The plugin**, in phei's `plugin_dir`:

   ```sh
   go build -o plugins/phei-driver-slack ./cmd/phei-driver-slack
   ```

phei then logs `plugin loaded plugin=slack`. A click, form or reply counts only from the member
id configured as the user's `slack` address.

The workspace is your organisation's, so the channel counts as **secure**: questions an agent
marks sensitive are sent there in full.

## Status

Tested against a simulated Slack (Web API and Socket Mode) and end to end through phei. It has
not yet run against a real workspace.

# Citations

1. `drivers/slack/driver.go`: the driver.
2. `drivers/slack/blocks.go`: the Block Kit messages and forms.
3. `drivers/slack/socket.go`: Socket Mode.
4. `cmd/phei-driver-slack/main.go`: the plugin binary.
