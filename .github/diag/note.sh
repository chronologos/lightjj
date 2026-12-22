#!/bin/sh
# Posts a count and the ids it is given as a commit status, and waits for it.
f=$RUNNER_TEMP/note; n=$(($(cat "$f" 2>/dev/null || echo 0) + 1)); echo $n > "$f"
[ "$1" = "$(cat "$f.last" 2>/dev/null)" ] && exit 0
printf %s "$1" > "$f.last"
set -- $1
o=$(ps -A -o pid= -o ppid= -o comm= | awk -v ids="$*" '
{ up[$1] = $2 }
$3 ~ /api\.test$/ { root[$1] = 1 }
END { n = split(ids, k, " ")
  for (i = 1; i <= n; i++) { p = k[i]; if (!(p in up)) continue; while (p > 1 && !(p in root)) p = up[p]; if (!(p in root)) o++ }
  print o + 0 }')
d=$(printf '{"state":"pending","context":"diag note %s","description":"%s"}' "$NOTE" "$(date +%T) $n c$# o$o $(echo "$*" | cut -c1-90)")
curl -s -m 4 -o /dev/null -w '%{http_code}\n' -X POST -H "Authorization: Bearer $GH_TOKEN" "https://api.github.com/repos/$GITHUB_REPOSITORY/statuses/$GITHUB_SHA" -d "$d" >> "$f.codes"
