---
type: Channel
title: "Rocket.Chat"
description: "The Rocket.Chat plugin: direct messages from a bot user, answers by reply, why there are no buttons, and how to set it up."
tags: [channel, rocketchat, plugin]
status: stable
timestamp: "2026-12-11T18:00:00Z"
generated: {by: "human:czeumer", at: "2026-11-27T14:42:15Z"}
sources:
  - drivers/rocketchat/driver.go
  - drivers/rocketchat/rest.go
  - drivers/rocketchat/realtime.go
  - cmd/phei-driver-rocketchat/main.go
---

# Rocket.Chat

The `rocketchat` plugin (`phei-driver-rocketchat`) sends each person direct messages from a
bot user: their agents' questions, and their runs. Both are edited in place as they change.

People **answer by replying**, either in the question's thread or, when only one question is
open, straight into the DM:

| Question | Reply with |
|---|---|
| yes/no | `yes` / `no` (also `y`, `ja`, `nein`, 👍, 👎, …) |
| choice | the option's number as listed, or its label |
| text | the answer |
| form | one `field: value` line per field, or a JSON object |

phei reads the reply against the question. A reply it accepts gets a ✅. If it can't read a
reply, it says why in the thread, for example "answer with the number of one of: 1. Staging,
2. Production". Once a question is settled, its message changes to "✅ Answered by alice via
teams: Production", whichever channel the answer came from. Every question also links to
phei's web inbox ("Answer in phei").

Text from agents can't mention anyone (`@all`, `@here`, `@bob`) or make a link with a text of
its choosing: phei breaks both with a zero-width space. A reply in a thread counts for the
question phei's own marker at the end of the message names, whatever an agent wrote above it.

Replies arrive over Rocket.Chat's realtime API on a connection the plugin opens to the server.
Rocket.Chat doesn't need to reach phei, so phei needs no public URL for it.

## Why there are no buttons

Rocket.Chat's interactive message blocks only report clicks to Rocket.Chat Apps, the
server-side Apps-Engine extensions. A bot using the REST API can only edit a message's text,
and the old attachment buttons are no longer documented. Replies work on every Rocket.Chat
version and in every client. A small Rocket.Chat App could add buttons later.

## Setup

1. **A bot user.** In *Administration → Users*, create a user, e.g. `phei`, with the **bot** role.
2. **A personal access token** for it. Log in as the bot, open *My Account → Personal Access
   Tokens*, and create one. Tick *Ignore Two Factor Authentication* if 2FA is enforced. Note
   the token and the user id shown with it.
   An administrator may first have to allow personal access tokens for the bot role:
   *Administration → Permissions → create-personal-access-tokens*.
3. **phei's config:**

   ```yaml
   drivers:
     rocketchat:
       server_url: https://chat.example.com
       user_id: <the bot's user id>
       token_env: PHEI_ROCKETCHAT_TOKEN     # or token: ...
   users:
     - id: alice
       addresses:
         rocketchat: id:<her user id>       # or her username: alice
       routes:
         - driver: rocketchat
   ```

4. **The plugin**, in phei's `plugin_dir`:

   ```sh
   go build -o plugins/phei-driver-rocketchat ./cmd/phei-driver-rocketchat
   ```

phei then logs `plugin loaded plugin=rocketchat`. A reply only counts when it comes from the
person configured as the user's `rocketchat` address.

**Use the user id.** A `rocketchat` address is a username, or `id:` and a Rocket.Chat user
id. People can change their username (when the server allows it), and someone else can then
take the old one and answer as that user. A user id never changes: find it in
*Administration → Users*, or with `GET /api/v1/users.info?username=alice`. phei looks up the
current username to open the DM. After phei restarts, a reply from someone with an `id:`
address counts once phei has sent them something again; until then, they answer through
the question's "Answer in phei" link.

Rocket.Chat is usually self-hosted, so the channel counts as **secure**: questions an agent
marks sensitive are sent there in full.

## Status

Tested against a simulated Rocket.Chat (REST and realtime API) and end to end through phei.
It has not yet run against a real server. It uses `dm.create`, `chat.sendMessage`,
`chat.update`, `chat.react` and `chat.getMessage`, plus the realtime
`stream-room-messages` subscription to `__my_messages__`.

# Citations

1. `drivers/rocketchat/driver.go`: the driver.
2. `drivers/rocketchat/rest.go`: the REST calls.
3. `drivers/rocketchat/realtime.go`: the realtime subscription.
4. `cmd/phei-driver-rocketchat/main.go`: the plugin binary.
