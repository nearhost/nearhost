#!/bin/sh
# Scans the agent skill with Snyk Agent Scan, the scan skills.sh shows as
# "Snyk" on the skill's page, so a warning shows up here before it goes public.
# skill-scan.yml runs it for pull requests that change the skill; to run it
# yourself, from the repository's root:
#
#   SNYK_TOKEN=... sh .github/scripts/skill-scan.sh
#
# From the environment:
#   SNYK_TOKEN  a Snyk API token (app.snyk.io/account), not a `snyk auth` login
#
# Needs uvx and jq. Exits 1 on any finding but the expected one below, with its
# file and line, or when the scan fails or finds no skill. Snyk's free tier
# allows few scans a day: when it refuses one, the script says so and exits 0,
# since nothing was scanned.
set -eu

version=0.7.1
skills=agents/nearhost/skills

# The one finding that is a warning, up to this score of 1000: the skill is
# there to ask Nearhost to add projects and open previews, each of which the
# user approves, and the scan calls that changing services. Any other finding,
# or a higher score, fails.
expected=modifying_system_services
expected_score=100

[ -n "${SNYK_TOKEN:-}" ] || {
	echo "SNYK_TOKEN is not set: Snyk Agent Scan needs an API token from https://app.snyk.io/account" >&2
	exit 1
}

# In a workflow, findings become annotations on the lines they cite.
gh=${GITHUB_ACTIONS:-false}

out=$(uvx --quiet "snyk-agent-scan@$version" scan --json "$skills")

errors=$(printf '%s' "$out" | jq -r '
	[.scan_path_responses[] | .error, .skill_risks[].error]
	| map(select(. != null)) | .[] | "\(.exception // "")\t\(.message)"')
if [ -n "$errors" ]; then
	if printf '%s\n' "$errors" | grep -q '^429'; then
		msg="Snyk Agent Scan did not scan the skill: its daily limit is reached. Run the skill-scan workflow again tomorrow."
		if [ "$gh" = true ]; then echo "::warning title=Skill not scanned::$msg"; else echo "$msg" >&2; fi
		exit 0
	fi
	printf '%s\n' "$errors" | cut -f2 | while IFS= read -r msg; do
		if [ "$gh" = true ]; then echo "::error title=Snyk Agent Scan failed::$msg"; else echo "Snyk Agent Scan failed: $msg" >&2; fi
	done
	exit 1
fi

count=$(printf '%s' "$out" | jq '[.scan_path_responses[].skill_risks[]] | length')
[ "$count" -gt 0 ] || {
	echo "Snyk Agent Scan found no skill in $skills" >&2
	exit 1
}

# One line per finding: error or warning, skill, risk, score, first file and
# line cited, all places cited, and the evidence, split by the unit separator.
# A tab would do for jq, but read treats tabs as whitespace and merges empty
# fields, so a finding that cites no place would shift its evidence into "Cited
# at". Locations are relative to the skill's directory, which is named after
# the skill.
findings=$(printf '%s' "$out" | jq -r --arg expected "$expected" --argjson most "$expected_score" '
	.scan_path_responses[].skill_risks[] as $s
	| $s.risk_indexes | to_entries[] | select(.value != null)
	| (.value.locations // []) as $l
	| (if .key == $expected and (.value.score | type == "number" and . <= $most) then "warning" else "error" end) as $level
	| [$level, $s.name, .key, (.value.score | tostring),
	   ($l[0].start.path // "SKILL.md"), ($l[0].start.line // 1 | tostring),
	   ([$l[] | "\(.start.path):\(.start.line // 1)"] | join(", ")),
	   (.value.evidence | gsub("\\s+"; " "))]
	| join("\u001f")')
if [ -z "$findings" ]; then
	echo "Snyk Agent Scan: no findings in $count skill(s)."
	exit 0
fi

printf '%s\n' "$findings" | while IFS="$(printf '\037')" read -r level skill risk score file line places evidence; do
	if [ "$gh" = true ]; then
		echo "::$level file=$skills/$skill/$file,line=$line,title=Snyk $risk ($score/1000)::$evidence${places:+ Cited at: $places}"
	else
		echo "$level: $skill: $risk ($score/1000) at ${places:-$file:$line}"
		echo "  $evidence"
	fi
done
if printf '%s\n' "$findings" | grep -q '^error'; then exit 1; fi
