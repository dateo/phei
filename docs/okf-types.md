---
type: Reference
title: "Concept types"
description: "The OKF type values this documentation uses, what each is for, and the frontmatter every page carries."
tags: [docs, okf, conventions]
status: stable
timestamp: "2026-12-03T10:00:00Z"
generated: {by: docs-agent/1, at: "2026-12-03T10:00:00Z"}
---

# Concept types

Every page of `docs/` is a concept of an
[Open Knowledge Format v0.2](https://github.com/GoogleCloudPlatform/knowledge-catalog/blob/main/okf/SPEC.md)
bundle: one Markdown file with YAML frontmatter. Its `type` comes from this table.

| `type` | Purpose |
| --- | --- |
| `Feature` | What a feature of phei does, how to use it and its limits |
| `Channel` | One channel (built in or a plugin): what people get, how they answer, setup and test status |
| `How-to` | The steps of one task |
| `Reference` | Material about the documentation itself, such as this table |

## What frontmatter does every page carry?

- `type`, `title` and a one-sentence `description`.
- `tags`, `status` (`draft`, `stable` or `deprecated`) and `timestamp`, the time of the page's last change.
- `generated`: who wrote the page (`by`) and when (`at`). `human:<GitHub login>` for a page a
  person wrote, `docs-agent/<n>` for a page an agent wrote. The actor names the role, not the model.
- `sources` on pages that describe code: the files the page is derived from. Such a page ends
  with `# Citations`, which says what each source contributes.

## What else belongs to the bundle?

- [index.md](index.md) lists every page; it is the only `index.md`, so it is the only one with
  frontmatter (`okf_version`).
- [log.md](log.md) records changes to the documentation under `## YYYY-MM-DD` headings, newest first.
- Diagrams are Mermaid code blocks. Links between pages are relative.
- `README.md` at the repository root stays plain Markdown without frontmatter and links here.
