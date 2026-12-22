#!/bin/bash
# The integration step as CI runs it, while a watcher posts what is running as a
# commit status, so that something is known even if the machine stops.
n=$1
shift
out="$RUNNER_TEMP/full-$n.json"
: > "$out"
[ -z "$TRACE" ] || : > "$TRACE"
# Nothing in the watcher waits for a list of processes: a and b are when one,
# without and with their arguments, was last read to its end.
post() {
  curl -s -m 5 -o /dev/null -X POST -H "Authorization: Bearer $GH_TOKEN" \
    "https://api.github.com/repos/$GITHUB_REPOSITORY/statuses/$GITHUB_SHA" \
    -d "$(printf '{"state":"pending","context":"diag %s","description":"%s"}' "$1" "$2")"
}
rm -f "$out.a" "$out.b"
(while :; do ps -A -o pid= > /dev/null; echo "$(date +%T)" > "$out.a"; sleep 2; done) &
w1=$!
(while :; do ps -A -ww -o args= > /dev/null; echo "$(date +%T)" > "$out.b"; sleep 2; done) &
w2=$!
(
  was=
  still=0
  while sleep 3; do
    last=$(grep '"Test"' "$out" | tail -2 | sed -nE 's/.*"Action":"(run|pass|fail)".*"Test":"([^"\\]*)".*/\1 \2/p' | sed 's/TestIntegration/TI/' | cut -c1-45 | tr '\n' ';')
    post "beat $n" "$(date +%T) a $(cat "$out.a" 2>/dev/null) b $(cat "$out.b" 2>/dev/null) $last"
    # No list for 20 s: which of the last ids noted has no answer of its own?
    # Then let them go on, and see whether the lists come again.
    b=$(cat "$out.b" 2>/dev/null)
    if [ "$b" != "$was" ]; then was=$b; still=0; else still=$((still + 1)); fi
    ids=$(cat "$RUNNER_TEMP/note.last" 2>/dev/null)
    if [ $still = 6 ]; then
      for p in $ids; do (ps -o args= -p $p > /dev/null; echo "$p" >> "$out.p") & done
      sleep 4
      post "probe $n" "$(date +%T) asked $(echo $ids | cut -c1-60) answered $(tr '\n' ' ' < "$out.p" | cut -c1-50)"
    fi
    if [ $still = 9 ]; then kill -CONT $ids; post "probe $n" "$(date +%T) go on"; fi
  done
) &
watcher=$!
if [ $# = 0 ]; then set -- -count=1 -timeout 5m -skip "$SHELL_TESTS" ./internal/...; fi
go test -json -tags integration "$@" > "$out" 2>&1
code=$?
kill $watcher $w1 $w2
python3 - "$out" <<'E'
import collections, json, sys
c = collections.Counter()
for l in open(sys.argv[1]):
    try:
        d = json.loads(l)
    except ValueError:
        print(l, end='')
        continue
    if d.get('Test') and d['Action'] in ('pass', 'fail', 'skip'):
        c[d['Action']] += 1
        if d['Action'] == 'fail' or d.get('Elapsed', 0) > 15:
            print(d['Action'], d['Elapsed'], d['Package'].split('/')[-1], d['Test'])
    elif not d.get('Test') and d['Action'] in ('pass', 'fail'):
        print('PACKAGE', d['Action'], d['Elapsed'], d['Package'])
print(dict(c))
E
if [ $code != 0 ]; then
  echo "PLACES"; grep -oE '(alias|shutdown)[a-z_]*_test\.go:[0-9]+' "$out" | sort | uniq -c
  grep -oE 'code\\*"?:\\*"[a-z_]+' "$out" | sort | uniq -c
  # the line that a test took for a number
  grep -oE 'Messages:.*\{.*line.*' "$out" | sed -E 's#/[^ ]*/#…/#g' | cut -c1-300
  if [ -n "$TRACE" ]; then echo "NOTES"; tail -90 "$TRACE"; fi
fi
exit $code
