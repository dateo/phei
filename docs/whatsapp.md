---
type: Channel
title: "WhatsApp"
description: "The WhatsApp plugin: messages from a business number through Meta's Cloud API, answers by button, list, reply or reaction, the 24-hour window and setup."
tags: [channel, whatsapp, plugin]
status: stable
timestamp: "2026-11-27T19:41:04Z"
generated: {by: "human:czeumer", at: "2026-11-27T19:41:04Z"}
sources:
  - drivers/whatsapp/driver.go
  - drivers/whatsapp/api.go
  - drivers/whatsapp/render.go
  - cmd/phei-driver-whatsapp/main.go
---

# WhatsApp

The `whatsapp` plugin (`phei-driver-whatsapp`) sends each person WhatsApp messages from a business
number of phei's own, through Meta's
[WhatsApp Business Cloud API](https://developers.facebook.com/docs/whatsapp/cloud-api): their
agents' questions, and their runs.

| Question | Answered with |
|---|---|
| yes/no | *Yes* / *No* buttons, a reply (`yes`, `no`, `ja`, …), or a 👍 / 👎 reaction |
| choice | buttons for up to 3 short options, a list for up to 10; else a numbered list to answer by number |
| text | a reply |
| form | a reply with one `field: value` line per field, or a JSON object |

When one question is open, just write the answer. When several are open, reply to the one you mean
(swipe it, or long-press → *Reply*). phei says so if a message could answer more than one.

An accepted answer gets a ✅ reaction. If phei can't read an answer, it says why, as a reply to it.
WhatsApp messages can't be edited. So when a question is settled on another channel, phei replies
to it with the outcome ("✅ Answered by bob via teams: Production"), and a tap after that gets
"This was already answered …". Every question also links to phei's web inbox ("Answer in phei").

Run updates are new messages, too. Only start and end go out, unless a route asks for `progress`.

## The 24-hour window

WhatsApp only lets a business write freely to someone within 24 hours of that person's last
message. Outside that window, only message **templates** that Meta has approved are allowed.

Without the window, phei sends the configured template, filled with a one-line summary such as
"claude-code asks: Ship 1.4.2? · answer in phei: https://…". The question itself waits. As soon as
the person answers the template (best with its quick-reply button) or writes anything, the window
is open again and the waiting questions follow, with their buttons. A run's start or end needs
nothing more than the template.

phei learns about the window from the messages people send. After a restart of the plugin, it
doesn't know and simply tries. If WhatsApp refuses the message for the closed window (error
131047), phei sends the template instead. Questions waiting for the window are kept only until the
plugin restarts; the link in the template still works after that.

Meta charges for template messages; see its pricing. Without a template configured, people outside
the window get nothing until they write to phei's number.

## Who may answer

An answer counts only when it comes from the number configured as the user's `whatsapp` address.
phei compares numbers by their digits, so `+49 151 1111111` in the config matches the
`491511111111` WhatsApp reports. Each webhook call must be signed with the app secret; phei refuses
any that is not. A button tap carries the question's id, but phei only takes it for a question of
the user who tapped.

Anyone can write to phei's number. People who aren't phei's users get no reply at all.

Messages through the Cloud API are decrypted at Meta. So the channel does not count as **secure**:
a question an agent marks sensitive is sent as a link only, without its text.

## Setup

1. **A Meta app with WhatsApp.** In the [Meta developer portal](https://developers.facebook.com/apps),
   create an app of type *Business*, add the *WhatsApp* product, and connect it to your Meta
   business portfolio. Add phei's business phone number under *WhatsApp → API Setup*. The number
   must not be in use with the WhatsApp app. Note its **phone number ID** (not the number itself).
2. **A permanent access token.** In *Business Settings → Users → System users*, add a system user,
   give it the app and the WhatsApp account, and generate a token with the
   `whatsapp_business_messaging` permission. The temporary token on the API Setup page expires
   after a day.
3. **The app secret**, under *App settings → Basic*.
4. **The webhook.** phei needs a public HTTPS URL (`public_url`). Under *WhatsApp →
   Configuration*, set the callback URL to `https://<phei>/inbound/whatsapp` and a verify token of
   your choosing, then subscribe to the **messages** field. Meta checks the URL right away, so phei
   must be running with the plugin configured (steps 6 and 7) when you save.
5. **The template.** In *WhatsApp Manager → Message templates*, create one of category *Utility*,
   for example `phei_notification` in English, with a body containing one variable and a quick-reply
   button:

   > You have news from phei: {{1}}
   >
   > [Show]

   Approval usually takes minutes to hours.
6. **phei's config:**

   ```yaml
   public_url: https://phei.example.com
   drivers:
     whatsapp:
       phone_number_id: "123456789012345"
       access_token_env: PHEI_WHATSAPP_TOKEN
       app_secret_env: PHEI_WHATSAPP_APP_SECRET
       verify_token_env: PHEI_WHATSAPP_VERIFY_TOKEN
       template:
         name: phei_notification
         language: en                     # the default
       # api_version: v23.0              # the default
   users:
     - id: alice
       addresses:
         whatsapp: "+49 151 11111111"
       routes:
         - driver: whatsapp
   ```

7. **The plugin**, in phei's `plugin_dir`:

   ```sh
   go build -o plugins/phei-driver-whatsapp ./cmd/phei-driver-whatsapp
   ```

phei then logs `plugin loaded plugin=whatsapp`.

## Status

Tested against a simulated Graph API, with webhook calls going through phei's `/inbound/whatsapp`
end to end. It has not yet run against Meta. It sends `text`, `interactive` (`button` and `list`),
`reaction` and `template` messages, and reads `text`, `interactive`, `button` and `reaction`
messages and the delivery `statuses`.

# Citations

1. `drivers/whatsapp/driver.go`: the driver.
2. `drivers/whatsapp/api.go`: the Cloud API calls.
3. `drivers/whatsapp/render.go`: the messages it sends.
4. `cmd/phei-driver-whatsapp/main.go`: the plugin binary.
