#!/usr/bin/env bash
# Applies the GitHub settings that OpenSSF Baseline Level 1 asks of the
# repository and the profile in .github/about.json (description, homepage,
# topics), and reports the organisation settings it depends on
# (OSPS-AC-01.01, OSPS-AC-02.01). Run it again whenever you like: it
# creates or updates, never deletes.
#
#   GITHUB_TOKEN=… scripts/github-settings.sh [owner/repo]   (default dateo/phei)
#
# The token needs repository administration (classic: repo + admin:org read).
# On a private repository the description, homepage and topics apply at once;
# rulesets, private vulnerability reporting and secret scanning may need the
# repository to be public (or a paid plan) and are reported, not fatal.
set -euo pipefail

repo="${1:-dateo/phei}"
org="${repo%%/*}"
api="https://api.github.com"
: "${GITHUB_TOKEN:?Set GITHUB_TOKEN (not printed, not stored)}"
root=$(cd "$(dirname "$0")/.." && pwd)

gh_api() { # method path [json-file]
	local args=(-sS --fail-with-body -X "$1" -H "Authorization: Bearer ${GITHUB_TOKEN}"
		-H "Accept: application/vnd.github+json" -H "X-GitHub-Api-Version: 2022-11-28")
	[[ $# -ge 3 ]] && args+=(--data-binary "@$3")
	curl "${args[@]}" "${api}$2"
}
json() { python3 -c "import json,sys; d=json.load(sys.stdin); print($1)"; }

echo "Description, homepage and topics from .github/about.json; issues on (OSPS-GV-02.01)"
profile=$(mktemp)
topics=$(mktemp)
trap 'rm -f "$profile" "$topics"' EXIT
python3 - "${root}/.github/about.json" "$profile" "$topics" <<'EOF'
import json, sys
about = json.load(open(sys.argv[1]))
json.dump({"description": about["description"], "homepage": about["homepage"], "has_issues": True}, open(sys.argv[2], "w"))
json.dump({"names": about["topics"]}, open(sys.argv[3], "w"))
EOF
gh_api PATCH "/repos/${repo}" "$profile" >/dev/null
gh_api PUT "/repos/${repo}/topics" "$topics" >/dev/null && echo "  done"

echo "Branch ruleset 'protect main' (no direct commits, no deletion, no force push, CI must pass)"
id=$( (gh_api GET "/repos/${repo}/rulesets" || echo "[]") | json "next((str(r['id']) for r in d if r['name']=='protect main'), '')")
if [[ -n "$id" ]]; then
	gh_api PUT "/repos/${repo}/rulesets/${id}" "${root}/.github/rulesets/main.json" >/dev/null && echo "  updated ruleset ${id}"
else
	gh_api POST "/repos/${repo}/rulesets" "${root}/.github/rulesets/main.json" >/dev/null && echo "  created" ||
		echo "  not available (private repository on a free plan?): run again once the repository is public"
fi

echo "Private vulnerability reporting (SECURITY.md points to it)"
gh_api PUT "/repos/${repo}/private-vulnerability-reporting" >/dev/null && echo "  enabled" || echo "  not available (private repository?): enable it once the repository is public"

echo "Secret scanning with push protection"
tmp=$(mktemp)
trap 'rm -f "$profile" "$topics" "$tmp"' EXIT
cat >"$tmp" <<'EOF'
{"security_and_analysis": {"secret_scanning": {"status": "enabled"}, "secret_scanning_push_protection": {"status": "enabled"}}}
EOF
gh_api PATCH "/repos/${repo}" "$tmp" >/dev/null && echo "  enabled" || echo "  not available (private repository?): enable it once the repository is public"

echo "Organisation ${org} (read only; change these in the organisation settings)"
gh_api GET "/orgs/${org}" | json "'  two-factor authentication required: %s\n  default member permission on repositories: %s' % (d.get('two_factor_requirement_enabled'), d.get('default_repository_permission'))"
echo "  Baseline Level 1 wants: two-factor authentication required = True; default permission = read or none."
