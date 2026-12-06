# Documentation update log

## 2026-12-06

* **Update**: [Claude Code](claude-code.md): a session that sends hook events after its `SessionEnd` (`claude --resume`, or another process of the same session) counts as running again. Before, it stayed closed for good, so it could not be added back to a team ("no running agent session").

## 2026-12-03

* **Update**: Set up `docs/` as an OKF bundle: frontmatter with `sources` and `# Citations` on all eleven pages, the [type list](okf-types.md), this log and the [index](index.md).
* **Update**: [Docker](docker.md): the image carries the licence at `/usr/share/doc/phei/LICENSE`.
* **Update**: The README's architecture sketch is a Mermaid diagram now, and its first paragraph is the one-sentence description of the GitHub page.
