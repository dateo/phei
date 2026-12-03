---
type: Channel
title: "Signal"
description: "The Signal plugin: messages from phei's own number through a signal-cli daemon, answers by reply or reaction, who may answer and how to set it up."
tags: [channel, signal, signal-cli, plugin]
status: stable
timestamp: "2026-11-27T19:29:32Z"
generated: {by: "human:czeumer", at: "2026-11-27T19:29:32Z"}
sources:
  - drivers/signal/driver.go
  - drivers/signal/client.go
  - cmd/phei-driver-signal/main.go
---

# Signal

The `signal` plugin (`phei-driver-signal`) sends each person Signal messages from a number of
phei's own: their agents' questions, and their runs. It talks to
[signal-cli](https://github.com/AsamK/signal-cli), which runs as a daemon next to phei and holds
that number's keys.

People **answer by replying**:

| Question | Reply with |
|---|---|
| yes/no | `yes` / `no` (also `y`, `ja`, `nein`, …), or react 👍 / 👎 to the question |
| choice | the option's number as listed, or its label |
| text | the answer |
| form | one `field: value` line per field, or a JSON object |

When one question is open, just write the answer. When several are open, reply to the one you mean
(swipe it, or long-press → *Reply*). phei says so if a message could answer more than one.

phei reads the reply against the question. A reply it accepts gets a ✅ reaction. If it can't read
a reply, it says why, quoting the reply, for example "answer with the number of one of: 1. Staging,
2. Production". Once a question is settled, the question changes to "✅ Answered by alice via teams:
Production", whichever channel the answer came from. Runs are edited in place as they progress.
Every question also links to phei's web inbox ("Answer in phei").

## Edits

Signal lets a message be edited only a limited number of times, and only for a limited time. phei
edits a message at most 10 times within 24 hours. Progress gets 7 of those edits, spaced out: the
first progress at once, then after 1, 2, 4, 8, 16 and 32 more minutes, so a long run still shows
progress an hour in. Progress in between is skipped. The remaining edits are kept for the run's
end and a question's outcome. Once those are used up, or the message is older than 24 hours, the
end or the outcome comes as a new message quoting the original.

## Who may answer

A reply counts only when it comes from the number (or Signal account id) configured as the
user's `signal` address. Signal authenticates senders, so a sender can't be forged the way a mail
`From` can. A quote proves nothing, though: anyone can make one up. So phei checks the sender, not
the quote.

Anyone who has phei's number can write to it. phei does not answer people who aren't its users,
not even to say so. Group messages are ignored.

Signal is end-to-end encrypted, so the channel counts as **secure**: questions an agent marks
sensitive are sent in full. The keys live with signal-cli on phei's host, so protect that host and
signal-cli's data directory like phei's own secrets.

## Setup

1. **A number for phei.** It must be able to receive an SMS or a voice call once, for
   registration. A landline works with `--voice`. You can't use a number that is already in use
   on a phone, unless you link signal-cli to that phone as a secondary device instead (step 2b).
2. **signal-cli** (version 0.13 or later), set up for that number. Either:

   a. Register the number directly with Signal. Registration usually asks for a captcha
      (see signal-cli's wiki, *Registration with captcha*):

      ```sh
      signal-cli -a +4915100000000 register --captcha '<signalcaptcha://…>'
      signal-cli -a +4915100000000 verify 123-456
      signal-cli -a +4915100000000 updateProfile --given-name phei
      ```

   b. Or link it to an existing Signal account as a secondary device: run
      `signal-cli link -n phei`, then scan the QR code it prints (as a `sgnl://` link) in the
      phone's *Settings → Linked devices*.

3. **The daemon**, in HTTP mode, kept running, for example as a systemd service:

   ```sh
   signal-cli -a +4915100000000 daemon --http 127.0.0.1:8080
   ```

   The daemon has no authentication. Bind it to localhost, or to an address only phei can reach.

4. **phei's config:**

   ```yaml
   drivers:
     signal:
       url: http://127.0.0.1:8080       # the default
       account: "+4915100000000"         # phei's number
   users:
     - id: alice
       addresses:
         signal: "+4915111111111"        # her number, in international form
       routes:
         - driver: signal
   ```

   Quote the numbers, as shown: unquoted, YAML may read `+4915…` as an integer. A user who hides their number from strangers can be addressed by their Signal account id
   (a UUID) instead. `account` is required when the daemon serves several numbers; with one, it can
   be left out, but then phei can't quote its own messages.

5. **The plugin**, in phei's `plugin_dir`:

   ```sh
   go build -o plugins/phei-driver-signal ./cmd/phei-driver-signal
   ```

phei then logs `plugin loaded plugin=signal`. Replies arrive over signal-cli's event stream
(`/api/v1/events`), which the plugin follows and resumes after a dropped connection. Signal
doesn't need to reach phei, so phei needs no public URL for it.

## Status

Tested against a simulated signal-cli daemon (JSON-RPC and event stream), and end to end through
phei. It has not yet run against a real signal-cli. It uses the `send` (including
`editTimestamp`, `quoteTimestamp` and `quoteAuthor`) and `sendReaction` methods, and reads
`dataMessage` with its `quote` and `reaction`.

# Citations

1. `drivers/signal/driver.go`: the driver.
2. `drivers/signal/client.go`: the signal-cli JSON-RPC client.
3. `cmd/phei-driver-signal/main.go`: the plugin binary.
