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
- A reply phei takes gets a ✅; one it can't read gets the reason in the thread.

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
