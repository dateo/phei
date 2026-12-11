---
type: Channel
title: "Mail"
description: "The mail plugin: questions and runs by e-mail over SMTP, answers by reply through IMAP, how replies are matched and how to set it up."
tags: [channel, mail, smtp, imap, plugin]
status: stable
timestamp: "2026-11-27T19:18:37Z"
generated: {by: "human:czeumer", at: "2026-11-27T19:18:37Z"}
sources:
  - drivers/mail/driver.go
  - drivers/mail/compose.go
  - drivers/mail/incoming.go
  - cmd/phei-driver-mail/main.go
---

# Mail

The `mail` plugin (`phei-driver-mail`) sends each person e-mail over SMTP: their agents'
questions, and their runs (the start, and the end as a reply to it, so both stay in one thread).
A mail cannot be changed once sent, so progress only goes out on routes that ask for
`progress` events.

Every question links to phei's web inbox ("Answer in phei"). With an IMAP mailbox configured,
people can also **answer by replying**:

| Question | Reply with |
|---|---|
| yes/no | `yes` / `no` (also `y`, `ja`, `nein`, 👍, 👎, …), or click *Yes* / *No* in the mail |
| choice | the option's number as listed, or its label, or click the option in the mail |
| text | the answer |
| form | one `field: value` line per field, or a JSON object |

Only the new text of a reply counts. The quoted mail below it and a signature after `-- ` are
cut off. The *Yes*, *No* and option buttons are `mailto:` links that open a reply with the
answer already filled in.

phei reads the reply against the question. It replies to say it passed the answer on, or why
it could not take it, for example "answer with the number of one of: 1. Staging, 2. Production".
Replies that are already too late get "This was already answered by bob via teams: Production".

## How replies are matched

Each question mail carries a tag such as `q_6cb5be0b8adfc140.2f9a…`. The tag is the question's
id, signed for the recipient's address with the plugin's secret. It appears twice:

- in **Reply-To**, as a plus-address: `phei+q_6cb5….2f9a…@example.com`;
- in the **Message-ID**, which a reply references in `In-Reply-To` and `References`.

A reply counts only when its tag is signed for its `From` address, and that address must be the
user's `mail` address in phei's config. A forwarded question answered by someone else is ignored.
So is an attempt to answer some other question with the tag.

The sender's address in a mail is easy to forge, though. The tag means a forger must also have
seen the question mail. To close that gap too, let the receiving mail server vouch for the
sender: with `trusted_authserv_id` set, phei only takes a reply when its topmost
`Authentication-Results` header (the one your server added on receipt) is from that server and
says `dmarc=pass` with `header.from=` the domain of the reply's `From`. Headers further down are
ignored: the sender can write anything there. Without `trusted_authserv_id`, phei logs a warning
at startup and takes replies on their `From` address and tag alone.

Mail is not end-to-end encrypted, so the channel does not count as **secure**. A question an
agent marks sensitive is sent as a link only, without its text, and replies to it are not read.

Automatic mail (out-of-office replies, bounces, mailing lists) is ignored. phei's own mail is
marked `Auto-Submitted`, so well-behaved autoresponders don't answer it in the first place.
For the others, phei sends one address at most 20 mails an hour in reply.

## Setup

1. **A mailbox for phei**, e.g. `phei@example.com`, reachable over SMTP (to send) and IMAP (to
   read replies). Give phei a mailbox of its own: it marks the replies it takes as read and
   leaves all other mail unread, but it does read everything that arrives.
2. **Plus-addressing.** Mail to `phei+anything@example.com` must arrive in phei's mailbox. Google
   Workspace, Gmail, Microsoft 365, Fastmail and most others do this out of the box. With
   Postfix, set `recipient_delimiter = +`. Without it, set `plus_addressing: false`: replies
   still match by their references, but the one-click buttons are left out.
3. **phei's config:**

   ```yaml
   drivers:
     mail:
       from: "phei <phei@example.com>"
       secret_env: PHEI_MAIL_SECRET        # signs the reply tags; any long random string
       smtp:
         host: smtp.example.com            # port 587 with STARTTLS unless given
         username: phei@example.com
         password_env: PHEI_MAIL_PASSWORD
       imap:                               # leave out to answer by link only
         host: imap.example.com            # port 993 with TLS unless given
         username: phei@example.com
         password_env: PHEI_MAIL_PASSWORD
       # trusted_authserv_id: mx.example.com
   users:
     - id: alice
       addresses:
         mail: alice@example.com
       routes:
         - driver: mail
           events: [ask, end]
   ```

   For `smtp` and `imap`, `security` is `tls` (implicit TLS), `starttls` or `none`. The default is
   `tls` on ports 465 and 993, else `starttls`. `imap.mailbox` picks another folder than `INBOX`.
   `imap.poll_interval` (default `1m`) is used only when the server has no IDLE. `reply_to` sets
   another address for replies than `from`. `confirm: false` drops the "phei passed your answer
   on" mails; mails explaining a reply phei could not take still go out.

   Keep `secret` the same across restarts. Without it, the plugin makes up a new secret each time
   it starts, and replies to mails sent before then no longer match.

4. **The plugin**, in phei's `plugin_dir`:

   ```sh
   go build -o plugins/phei-driver-mail ./cmd/phei-driver-mail
   ```

phei then logs `plugin loaded plugin=mail`. Replies arrive over IMAP IDLE on a connection the
plugin opens, so the mail server doesn't need to reach phei.

The plugin logs in with a username and password (SMTP `AUTH PLAIN`, IMAP `LOGIN`). Microsoft
365 no longer allows that for IMAP, and Gmail needs an app password for it. For Microsoft 365
mailboxes, the `outlook` channel of the [microsoft](microsoft.md) plugin is the better fit.

## Status

Tested against an SMTP server (go-smtp) and an in-memory IMAP server (go-imap), and end to end
through phei with the plugin binary. It has not yet run against a real mail provider.

# Citations

1. `drivers/mail/driver.go`: the driver.
2. `drivers/mail/compose.go`: the mails it sends.
3. `drivers/mail/incoming.go`: matching replies to questions.
4. `cmd/phei-driver-mail/main.go`: the plugin binary.
