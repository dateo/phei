---
type: Channel
title: "Matrix"
description: "The Matrix plugin: direct messages from a bot account, answers by reaction or reply, setup, homeservers with MAS and optional end-to-end encryption."
tags: [channel, matrix, encryption, plugin]
status: stable
timestamp: "2026-12-11T17:00:00Z"
generated: {by: "human:czeumer", at: "2026-11-27T20:05:12Z"}
sources:
  - drivers/matrix/driver.go
  - drivers/matrix/render.go
  - drivers/matrix/crypto.go
  - cmd/phei-driver-matrix/main.go
  - hack/matrix-synapse.sh
---

# Matrix

The `matrix` plugin (`phei-driver-matrix`) sends each person direct messages from a bot
account: their agents' questions, and their runs. Both are edited in place as they change.
End-to-end encryption is optional (see [Encryption](#encryption)).

People **answer by reacting** to the question or by **replying in its thread**. When only one
question is open, a message straight into the DM also works.

| Question | React with | or reply with |
|---|---|---|
| yes/no | 👍 / 👎 (the bot offers both) | `yes` / `no` (also `y`, `ja`, `nein`, …) |
| choice | the option's number, 1️⃣ to 🔟 (offered for up to ten options) | the option's number as listed, or its label |
| text | | the answer |
| form | | one `field: value` line per field, or a JSON object |

phei reads the answer against the question. A typed reply it accepts gets a ✅. If phei can't
read an answer, the bot says why in the question's thread, for example "answer with the number
of one of: 1. Staging, 2. Production". Once a question is settled, its message changes to
"✅ Answered by alice via slack: Production", whichever channel the answer came from, and the
bot withdraws the reactions it offered. Every question also links to phei's web inbox
("Answer in phei").

Events arrive over `/sync` on a connection the plugin opens to the homeserver. The homeserver
doesn't need to reach phei, so phei needs no public URL for Matrix.

The bot also joins direct chats people start with it, so a DM opened from either side works.
Text from agents can't mention anyone: every message carries empty `m.mentions`, and `@room` is
defused. A reply or reaction counts for the question phei's own marker at the end of the
message names, whatever an agent wrote above it.

## Talking to agents

Each run's message is also where you reach the agent behind it, as with the buttons in
phei's web inbox:

| On the run's message | The agent… |
|---|---|
| reply in its thread | takes your text as a new instruction (a prompt) |
| react ⏹ (offered by the bot), or reply `!stop` | stops as soon as it is safe and ends its run as cancelled |
| react 🔄 (offered by the bot), or reply `!status` | reports where it is; the run's message updates |

**Straight into the DM** works when there is just one thing to talk to. A message outside any
thread answers the only open question. With no question open, it goes to the only active run, as
a prompt, or as a stop or status request for `!stop` and `!status`. `!stop` and `!status` always
mean a run, even while a question is open. With several open questions or several active runs,
the bot asks you to reply in the right thread instead of guessing.

A prompt phei passes on gets a ✅. For ⏹ and 🔄 the bot confirms in the thread. Only the person
the agent works for can do this, and only while the run is active. Otherwise the bot says why
in the thread. Once the run ends, the bot withdraws ⏹ and 🔄. Other reactions on a run's
message are just reactions.

MCP can't push into an agent's conversation, so the agent gets your message **with its next
phei call**, between steps of its work. Run messages carry their run's id (`phei r_…`), so
threads and reactions also work after the plugin restarts. Messages straight into the DM reach
a run again once the plugin has seen it since restarting, that is with the run's next update.

## Setup

0. **Find the homeserver.** Users often only know the Element address, e.g.
   `https://chat.example.org`. The homeserver, which is what phei talks to, can live elsewhere.
   Element's `config.json` names it, and so does the server's `.well-known`:

   ```sh
   curl -s https://chat.example.org/config.json | jq '.default_server_config'
   curl -s https://example.org/.well-known/matrix/client
   ```

   For example, `"base_url": "https://matrix.example.org", "server_name": "example.org"` means
   `homeserver: https://matrix.example.org`, with Matrix IDs like `@phei:example.org`. Matrix IDs
   use the **server name**, which can differ from the homeserver's host name.

   Then check how people log in there:

   ```sh
   curl -s https://matrix.example.org/_matrix/client/v3/login | jq '[.flows[].type]'
   curl -s https://matrix.example.org/_matrix/client/v1/auth_metadata | jq .issuer
   ```

   If `m.login.password` is missing and `auth_metadata` names an issuer, the server delegates
   login to MAS (the Matrix Authentication Service) or another OIDC provider. Follow
   [Homeservers with MAS](#homeservers-with-mas-sso-only) for steps 1 and 2.

1. **A bot account** on your homeserver, e.g. `@phei:example.org`. On Synapse:

   ```sh
   register_new_matrix_user -c /data/homeserver.yaml -u phei --no-admin
   ```

2. **Credentials**, one of:
   - a **password** (`password_env`). The plugin logs in itself. Without encryption it reuses
     the device `PHEI` (`device_id`), so restarts don't pile up devices. With encryption it
     keeps the device in its store. **Use this with encryption.**
   - an **access token** (`access_token_env`) of a device that only phei uses, e.g. from a
     login:

     ```sh
     curl -s https://matrix.example.org/_matrix/client/v3/login -d '{"type":"m.login.password",
       "identifier":{"type":"m.id.user","user":"phei"},"password":"…","device_id":"PHEI"}'
     ```

     Don't take the token of an Element session: with encryption, the plugin would act as that
     session's device without its keys.

3. **phei's config:**

   ```yaml
   drivers:
     matrix:
       homeserver: https://matrix.example.org
       user_id: "@phei:example.org"
       password_env: PHEI_MATRIX_PASSWORD     # or access_token_env
   users:
     - id: alice
       addresses:
         matrix: "@alice:example.org"         # her Matrix ID
       routes:
         - driver: matrix
   ```

4. **The plugin**, in phei's `plugin_dir`:

   ```sh
   go build -o plugins/phei-driver-matrix ./cmd/phei-driver-matrix                 # without encryption
   CGO_ENABLED=1 go build -tags goolm -o plugins/phei-driver-matrix ./cmd/phei-driver-matrix   # with
   ```

5. **Secrets, and starting phei.** `phei serve` takes the bot's token, password and pickle key
   only from its environment; it doesn't read `.env` for drivers. Keep them in a file only you
   can read, outside the repository:

   ```sh
   mkdir -p ~/.local/state/phei && chmod 700 ~/.local/state/phei
   umask 077; cat > ~/.local/state/phei/matrix.env <<EOF
   PHEI_MATRIX_TOKEN=<the bot's access token>
   PHEI_MATRIX_PICKLE_KEY=$(openssl rand -hex 32)
   EOF
   ```

   Generate the pickle key once and keep it: it unlocks the store. Then start phei with the
   file loaded. phei reloads plugin binaries by itself, but it reads `phei.yaml` only at
   startup, so a changed config needs a restart:

   ```sh
   set -a; . ~/.local/state/phei/matrix.env; set +a
   phei serve
   ```

phei then logs `plugin loaded plugin=matrix`. An answer counts only when it comes from the
Matrix ID configured as the user's `matrix` address. Check each person's ID in Element under
*Settings → Account* (`@name:server-name`); a wrong one makes phei refuse their answers. On the
first question, the bot invites the person to a DM; they accept it, then answer there.

## Homeservers with MAS (SSO only)

Servers that delegate login to MAS offer only `m.login.sso` and `m.login.token`, and usually
have open registration off. The bot can't log in with a password there, so it uses an
**access token**, and the account and token come from MAS's admin CLI. Someone with access to
MAS runs:

```sh
mas-cli manage register-user phei                       # creates @phei:<server name>
mas-cli manage issue-compatibility-token phei PHEIBOT   # prints an access token for device PHEIBOT
```

`register-user` asks for confirmation unless given `-y`. No password is needed, because the bot
uses the token. The bot needs no admin rights, so don't add
`--yes-i-want-to-grant-synapse-admin-privileges`.

**With the Element Server Suite Helm chart** (`matrix-stack`), `mas-cli` isn't installed
anywhere on your machine. It ships in the MAS container, so run it there. With the release
called `ess` in namespace `ess`:

```sh
K="kubectl -n ess exec deploy/ess-matrix-authentication-service -c matrix-authentication-service --"
$K mas-cli manage register-user -y -d phei phei
$K mas-cli manage issue-compatibility-token phei PHEIBOT
```

To see that the token works and belongs to the right device:

```sh
curl -s -H "Authorization: Bearer $PHEI_MATRIX_TOKEN" \
  https://matrix.example.org/_matrix/client/v3/account/whoami   # {"user_id":"@phei:…","device_id":"PHEIBOT"}
```

Give the token a fixed device ID, as above. With encryption, the bot's keys belong to that
device, and they live in the plugin's store. If the store is lost, issue a token for a new
device ID.

The config is the usual one with `access_token_env` instead of `password_env`:

```yaml
drivers:
  matrix:
    homeserver: https://matrix.example.org
    user_id: "@phei:example.org"
    access_token_env: PHEI_MATRIX_TOKEN
    encryption:
      store: /home/you/.local/state/phei/matrix.db
      pickle_key_env: PHEI_MATRIX_PICKLE_KEY
```

**Cross-signing without a password.** On its first start the bot sets up cross-signing. Synapse
accepts an account's *first* cross-signing keys without re-authentication, so this normally
works with a token alone, and the bot writes the recovery key next to its store. If the account
already has keys, for example after the store was lost, give the bot that recovery key
(`recovery_key_env`). The bot never replaces existing cross-signing keys, because that would
undo everyone's verification of it. Without the recovery key, encryption still works, but the
bot's device shows as unverified.

## Encryption

Element encrypts new direct chats by default. Without encryption, the bot creates
**unencrypted** DMs. If someone writes to it in an encrypted room, it says once that it can't
read that, and keeps asking in its unencrypted DM.

With an `encryption` section, the bot encrypts like any other client: it creates encrypted
DMs, reads encrypted replies, and shares its message keys with the person's devices.

```yaml
drivers:
  matrix:
    homeserver: https://matrix.example.org
    user_id: "@phei:example.org"
    password_env: PHEI_MATRIX_PASSWORD
    encryption:
      store: /var/lib/phei/matrix.db           # SQLite: keys, sessions, room state, sync position
      pickle_key_env: PHEI_MATRIX_PICKLE_KEY   # encrypts the secrets in the store
      # recovery_key_env: PHEI_MATRIX_RECOVERY_KEY
      # share_keys_with: all                   # or cross-signed
```

- **Build tag.** Encryption needs the plugin built with `-tags goolm` (pure-Go Olm, and cgo for
  SQLite). A build without it refuses an `encryption` section and says so.
- **The store is the bot's identity.** If you lose it, the bot needs a new device: with a
  password it logs in as one by itself; with an access token, give it a token of a new device.
  It can't read anything sent to the old device. Back the store up together with the pickle
  key. Only one plugin may use a store at a time.
- **Verification.** On its first start with a password, the bot sets up cross-signing for its
  account, signs its own device, and writes the new recovery key to `<store>.recovery-key`
  (mode 0600). People's clients then show the bot's device as verified by its owner rather
  than as an unknown device. If the account already has cross-signing keys, for example after
  the store was lost, give the bot that recovery key (`recovery_key` or `recovery_key_env`).
  With an access token and no password, see
  [cross-signing without a password](#homeservers-with-mas-sso-only).
- **Who gets the keys.** `share_keys_with: all` (the default) shares message keys with every
  device of the person. `cross-signed` shares them only with devices the person verified
  themselves, which stops a device someone added to their account from reading along. Their
  unverified devices then show "Unable to decrypt".
- **When the bot can't decrypt something**, it says so in the room, so the person doesn't wait
  for an answer that never arrived.
- **Unencrypted events in an encrypted room are ignored.** People's clients encrypt there, so a
  plain message or reaction did not come from them; the plugin logs it and does not take it as
  an answer.
- The bot keeps its sync position in the store, so after a restart it also handles answers
  sent while it was down. Without encryption it starts from the present.
- **Back up three things together:** the store (`matrix.db`), its `matrix.db.recovery-key`, and
  the pickle key (e.g. in `matrix.env`). The store alone is useless without the pickle key, and
  without the recovery key a new device can't be verified again.

The channel counts as **secure** only with encryption: then questions an agent marks sensitive
are sent in full. Without encryption the homeserver keeps messages in plain text, and
federation copies them to other servers, so those questions get only the link to phei.

## Status

Tested against a real Synapse, end to end through phei and with and without encryption.
Encrypted messages and replies were checked from the person's side with an encrypting client,
including the bot's cross-signed device and a restart in the middle of a question. To run the
tests:

```sh
eval "$(hack/matrix-synapse.sh)"     # a throwaway Synapse in Docker
go test -race -tags goolm ./drivers/matrix/
docker rm -f phei-synapse
```

# Citations

1. `drivers/matrix/driver.go`: the driver.
2. `drivers/matrix/render.go`: the messages it sends.
3. `drivers/matrix/crypto.go`: end-to-end encryption (build tag goolm).
4. `cmd/phei-driver-matrix/main.go`: the plugin binary.
5. `hack/matrix-synapse.sh`: the throwaway Synapse for the tests.
