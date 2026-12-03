---
okf_version: "0.2"
---

# phei documentation

Documentation of phei, the MCP server through which AI agents keep their humans informed and ask
them things on the channel each person uses. The [README](../README.md) covers the tools, the
security model, the quick start and the configuration; these pages go into the channels and
features one by one.

## Features

* [Agent teams](agent-teams.md) - How one user's agents form a team through phei, see each other's work and pressure, hand tasks to peers and workers, and follow a leader.
* [Claude Code](claude-code.md) - The phei plugin for Claude Code: its MCP tools and the hooks that report turns, hand over messages, stop Claude and ask permission prompts through phei.

## Running phei

* [Docker](docker.md) - How to run the phei image with every channel plugin: the config and state paths, a Compose file, own or signed plugins, Signal and building the image.

## Channels

* [Mail](mail.md) - The mail plugin: questions and runs by e-mail over SMTP, answers by reply through IMAP, how replies are matched and how to set it up.
* [Matrix](matrix.md) - The Matrix plugin: direct messages from a bot account, answers by reaction or reply, setup, homeservers with MAS and optional end-to-end encryption.
* [Rocket.Chat](rocketchat.md) - The Rocket.Chat plugin: direct messages from a bot user, answers by reply, why there are no buttons, and how to set it up.
* [Signal](signal.md) - The Signal plugin: messages from phei's own number through a signal-cli daemon, answers by reply or reaction, who may answer and how to set it up.
* [Slack](slack.md) - The Slack plugin: direct messages from the phei app with buttons, menus and forms for answers, and how to set up the app.
* [Teams and Outlook](microsoft.md) - The Microsoft plugin: Adaptive Cards in Teams and Actionable Messages in Outlook through one Azure Bot, with the setup from app registration to phei's config.
* [Web Push](webpush.md) - The built-in Web Push channel: encrypted browser push notifications for questions and runs, how to turn it on, answer, keep the keys and configure it.
* [WhatsApp](whatsapp.md) - The WhatsApp plugin: messages from a business number through Meta's Cloud API, answers by button, list, reply or reaction, the 24-hour window and setup.

## About these docs

* [Concept types](okf-types.md) - The OKF type values this documentation uses, what each is for, and the frontmatter every page carries.
* [Change log](log.md) - What changed in this documentation, newest first.
