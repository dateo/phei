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
defused.

## Setup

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

phei then logs `plugin loaded plugin=matrix`. An answer counts only when it comes from the
Matrix ID configured as the user's `matrix` address.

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
  With an access token and no password, the bot can set up cross-signing only if the
  homeserver allows that without re-authentication. Otherwise encryption still works, but the
  bot's device stays unverified.
- **Who gets the keys.** `share_keys_with: all` (the default) shares message keys with every
  device of the person. `cross-signed` shares them only with devices the person verified
  themselves, which stops a device someone added to their account from reading along. Their
  unverified devices then show "Unable to decrypt".
- **When the bot can't decrypt something**, it says so in the room, so the person doesn't wait
  for an answer that never arrived.
- The bot keeps its sync position in the store, so after a restart it also handles answers
  sent while it was down. Without encryption it starts from the present.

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
