#!/bin/sh
# Posts the ids it is given as a commit status, and waits for the answer. Then,
# without waiting, how many of them aren't below the test program, if any.
[ "$1" = "$(cat "$RUNNER_TEMP/note.last" 2>/dev/null)" ] && exit 0
printf %s "$1" > "$RUNNER_TEMP/note.last"
set -- $1
post() {
  curl -s -m 4 -o /dev/null -w '%{http_code}\n' -X POST -H "Authorization: Bearer $GH_TOKEN" \
    "https://api.github.com/repos/$GITHUB_REPOSITORY/statuses/$GITHUB_SHA" \
    -d "$(printf '{"state":"pending","context":"diag note %s","description":"%s"}' "$NOTE" "$(date +%T) $*")" >> "$RUNNER_TEMP/note.codes"
}
post "c$# $(echo "$*" | cut -c1-110)"
(
  o=$(ps -A -o pid= -o ppid= -o comm= | awk -v ids="$*" '
{ up[$1] = $2 }
$3 ~ /api\.test$/ { root[$1] = 1 }
END { n = split(ids, k, " ")
  for (i = 1; i <= n; i++) { p = k[i]; if (!(p in up)) continue; while (p > 1 && !(p in root)) p = up[p]; if (!(p in root)) o++ }
  print o + 0 }')
  [ "$o" = 0 ] || post "o$o"
) > /dev/null 2>&1 &
