---
type: Channel
title: "Web Push"
description: "The built-in Web Push channel: encrypted browser push notifications for questions and runs, how to turn it on, answer, keep the keys and configure it."
tags: [channel, webpush, notifications, vapid]
status: stable
timestamp: "2026-12-11T17:00:00Z"
generated: {by: "human:czeumer", at: "2026-11-30T09:11:32Z"}
sources:
  - drivers/webpush/driver.go
  - drivers/webpush/vapid.go
  - drivers/webpush/encrypt.go
---

# Web Push

The `webpush` channel is built into phei. It sends browser push notifications: your agents'
questions, and their runs starting and ending, on your desktop or phone, even when no phei tab is
open. It needs no account with anyone. phei signs its pushes with a VAPID key pair (RFC 8292) that it
makes on its first start, and encrypts each one for the browser it goes to (RFC 8291), so the push
service in between (Google, Mozilla, Apple, Microsoft) cannot read them.

## Turning it on

1. Route something to it, for example:

   ```yaml
   users:
     - id: alice
       routes:
         - driver: inbox
         - driver: webpush
           events: [ask, end]
   ```

2. In the web inbox, open **Settings → Notifications** and press **Turn on** in each browser that
   should get them. **Send a test** checks the whole path. The same card lists your other browsers,
   and you can remove them there.

That is all. With no `drivers.webpush` section, phei uses the defaults.

## Answering

| Question | On the notification |
|---|---|
| yes/no | **Yes** / **No** buttons |
| choice with two options | a button for each |
| anything else | a click opens the answer page |

Chrome and Edge show up to two buttons. Firefox and Safari show none: there, a click opens the
answer page. A button answers through the question's signed answer link, so the browser doesn't
need to be logged in. Once a question is settled, here or on any other channel, phei quietly
replaces its notification with "Answered by alice via slack" (or "Expired" / "Cancelled"), if it is
still on screen. High-urgency questions stay on screen until you deal with them.

Notifications can show on lock screens, so phei treats this channel as not secure. A sensitive
question arrives only as "An agent needs your answer to a sensitive question", and the answer page
shows the rest.

## Requirements

- Browsers allow push only on **https** or on `localhost`. Put phei behind a TLS proxy and set
  `public_url` to it (you want that anyway once phei is reachable from the network).
- On iPhone and iPad (iOS 16.4+), add phei to the home screen first and turn notifications on
  from there.
- phei must reach the push services over https: `fcm.googleapis.com`,
  `updates.push.services.mozilla.com`, `web.push.apple.com`, `*.notify.windows.com`.
  A browser chooses its push endpoint, so phei does not follow redirects, and when it connects
  directly it refuses endpoints that resolve to loopback, private, link-local or carrier-grade
  NAT addresses. With `HTTPS_PROXY` set (and the endpoint not in `NO_PROXY`), pushes go
  through the proxy: the proxy resolves the name, so phei only refuses endpoints written as
  such an address or as `localhost`, and the proxy should refuse internal destinations itself.

## Keys

On the first start phei makes the key pair and writes it to `webpush-vapid.pem` (mode 0600). The
file goes next to `state_file`, which is writable even where the config is mounted read-only (as in
the [Docker image](docker.md)). Without a `state_file` it goes next to the config. Keep the file:
browsers subscribe to its public key, and with a new key pair every browser has to be turned on
again.

Subscriptions live in the state file. Without one they are lost on restart. A browser that
unsubscribed, or whose subscription expired, is forgotten the first time its push service says so.
A browser moves to another user only when it subscribes again with the same keys; the endpoint
alone does not move it. When a push service refuses a push, phei reports only its status; what
the service said goes to the debug log.

## Configuration

All optional:

```yaml
drivers:
  webpush:
    # How push services can reach whoever runs phei (part of the signed
    # token): a mailto: or https: URL. Default: public_url if it is https,
    # else mailto:phei@localhost. Apple wants a real one.
    subject: mailto:ops@example.org
    # The key pair; relative to the state file's directory.
    key_file: webpush-vapid.pem
    # How long a push service keeps a notification for a browser that is
    # offline.
    ttl: 24h
```

# Citations

1. `drivers/webpush/driver.go`: the channel.
2. `drivers/webpush/vapid.go`: the VAPID key pair (RFC 8292).
3. `drivers/webpush/encrypt.go`: payload encryption (RFC 8291).
