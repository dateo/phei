---
type: Channel
title: "Teams and Outlook"
description: "The Microsoft plugin: Adaptive Cards in Teams and Actionable Messages in Outlook through one Azure Bot, with the setup from app registration to phei's config."
tags: [channel, teams, outlook, azure, plugin]
status: stable
timestamp: "2026-12-11T17:00:00Z"
generated: {by: "human:czeumer", at: "2026-11-27T14:09:54Z"}
sources:
  - drivers/microsoft/driver.go
  - drivers/microsoft/cards.go
  - drivers/microsoft/auth.go
  - drivers/microsoft/manifest.go
  - cmd/phei-driver-microsoft/main.go
---

# Teams and Outlook

The `microsoft` plugin (`phei-driver-microsoft`) serves two channels:

| Channel | What the user gets | Edits in place | Answers |
|---|---|---|---|
| `teams` | Adaptive Cards in their 1:1 chat with the phei bot. Progress updates the same card. | yes | card buttons and inputs |
| `outlook` | An Actionable Message: a mail with the same card, plus a plain HTML body for other mail clients | no (the card refreshes when the mail is opened) | card buttons and inputs, or the "Answer in phei" link |

Both use **one Azure Bot**. Card buttons are Universal Actions (`Action.Execute`), so clicks
from Teams *and* Outlook arrive at the bot's messaging endpoint, which is phei's
`/inbound/teams/messages`. phei checks the Bot Framework token on every request, takes only
activities from Teams (`msteams`) and Outlook of the configured `tenant_id`, then applies the
answer. Links in text from agents show as text, not as links with a text of the agent's choosing. The card the user clicked then shows the outcome, including "already answered by
bob via inbox".

People are identified by their **Entra object id** in both clients. A user's `teams` address
is that id, and their `outlook` address is their mailbox:

```yaml
users:
  - id: alice
    addresses:
      teams: 6f1c2a9e-0000-0000-0000-000000000000   # Entra object id
      outlook: alice@example.com
    routes:
      - driver: inbox
      - driver: teams
      - driver: outlook        # mail only if Teams stays unanswered for an hour
        events: [ask]
        after: 1h
```

An answer given in Outlook is matched against the `teams` address too. That address is
therefore needed even for someone who only uses mail.

## What you need

- phei reachable from Microsoft over **HTTPS**: `public_url` in phei's config.
- An Entra tenant where you can register apps and grant admin consent.
- For Teams: permission to upload a custom app and to install it for users.
- For Outlook: a mailbox to send from, and access to the Actionable Email Developer Dashboard.

## 1. App registration

In the Entra admin center, under **App registrations → New registration**:

- Supported account types: **single tenant**.
- Create a **client secret** under *Certificates & secrets*.
- Note the **Application (client) id** and the **Directory (tenant) id**.

For Outlook, also go to **API permissions → Add → Microsoft Graph → Application permissions →
`Mail.Send`**, then **Grant admin consent**. `Mail.Send` as an application permission can send as
*any* mailbox. Limit it to phei's sender with an Exchange application access policy:

```powershell
New-ApplicationAccessPolicy -AppId <app id> -PolicyScopeGroupId phei-senders@example.com `
  -AccessRight RestrictAccess -Description "phei may only send as its own mailbox"
```

`phei-senders` is a mail-enabled security group that contains only the sender mailbox.

## 2. Azure Bot

Create an **Azure Bot** resource:

- **Type of App: Single Tenant**, using the app registration from step 1.
- **Configuration → Messaging endpoint**: `https://<public_url>/inbound/teams/messages`
- **Channels**: add **Microsoft Teams**. For Outlook, also add **Outlook**, which carries
  Actionable Message actions to the bot.

## 3. Teams app

The bot reaches a user only once the phei app is installed for them. A Teams bot can't start
a chat with someone who doesn't have it. Make the app package:

```sh
phei-driver-microsoft manifest -app-id <app id> -website https://example.com -o phei-teams.zip
```

Upload `phei-teams.zip` in the **Teams admin center → Manage apps → Upload**. Then either:

- install it for the users with an **app setup policy**, which installs and pins it; or
- let users add it themselves from *Built for your org*.

Raise `-version` for every new upload.

## 4. Actionable Messages (Outlook)

Register a provider in the [Actionable Email Developer Dashboard](https://outlook.office.com/connectors/oam/publish):

- **Sender email**: phei's sender mailbox.
- **Target URLs**: your `public_url`.
- **Scope**: *Organization*. A tenant admin approves it at the same page.
- Choose **Universal Actions** and enter the bot's app id.

Note the **Provider id (originator)**. Without it, Outlook shows only the plain mail with the
"Answer in phei" link, which still works.

## 5. phei

Build the plugin into phei's `plugin_dir`:

```sh
go build -o plugins/phei-driver-microsoft ./cmd/phei-driver-microsoft
```

And configure it:

```yaml
public_url: https://phei.example.com
drivers:
  microsoft:
    tenant_id: <directory (tenant) id>
    app_id: <application (client) id>
    app_secret_env: PHEI_MS_SECRET      # or app_secret: ...
    outlook:                            # leave out to use Teams only
      sender: phei@example.com
      originator_id: <provider id from step 4>
```

phei loads the plugin on start, or as soon as the binary appears in `plugin_dir`. The log
then shows `plugin loaded plugin=microsoft channels=[teams outlook]`.

Optional settings:

| Key | Default | For |
|---|---|---|
| `service_url` | `https://smba.trafficmanager.net/teams/` | Teams proactive messages before the first activity tells the real one; use the GCC/GCC High/DoD URL in those clouds |
| `bot_name` | `phei` | the bot's name in new chats |
| `login_url`, `graph_url`, `openid_url`, `token_issuer`, `connector_scope` | public cloud | other clouds |

## Troubleshooting

- **`403 … ForbiddenOperationException` on delivery**: the app is not installed for that user (step 3).
- **`401` on `/inbound/teams/messages`**: the token didn't check out. Typical causes are a
  wrong `app_id`, a bot that isn't single tenant, or a clock that is far off.
- **`403` on `/inbound/teams/messages`**: the activity came from another Bot Framework channel
  (Web Chat, Direct Line, …) or from a tenant other than `tenant_id`. phei takes only Teams and
  Outlook in your tenant.
- **The card in Outlook has no buttons**: the provider isn't approved yet, `originator_id` is
  missing, or the sender doesn't match the registration. The mail still carries the
  "Answer in phei" link.
- **An answer is refused with "no known user"**: the clicking user's Entra object id isn't
  the `teams` address of the user the question was for.

## Status

The plugin has been tested against a simulated Microsoft (tokens, signing keys, Bot Connector,
Graph) and end to end through phei. It has not yet run against a real tenant. Expect the first
setup to surface details worth fixing.

# Citations

1. `drivers/microsoft/driver.go`: the driver.
2. `drivers/microsoft/cards.go`: the Adaptive Cards.
3. `drivers/microsoft/auth.go`: checking Bot Framework tokens.
4. `drivers/microsoft/manifest.go`: the Teams app manifest.
5. `cmd/phei-driver-microsoft/main.go`: the plugin binary.
