#!/bin/bash
# The integration step as CI runs it, while a watcher posts what is running as a
# commit status, so that something is known even if the machine stops.
n=$1
shift
out="$RUNNER_TEMP/full-$n.json"
: > "$out"
(
  while sleep 3; do
    last=$(grep -E '"Action":"(run|pass|fail)"' "$out" | grep '"Test"' | tail -3 | sed -E 's/.*"Action":"([a-z]*)".*"Package":"[^"]*\/([a-z]*)".*"Test":"([^"]*)".*/\1 \2 \3/; s/TestIntegration/TI/' | tr '\n' ';')
    all=$(ps -A -o stat= | wc -l | tr -d ' ')
    stopped=$(ps -A -o stat= | grep -c '^T')
    load=$(sysctl -n vm.loadavg | awk '{print $2}')
    text="$(date +%T) n$all T$stopped l$load $last"
    curl -s -m 5 -o /dev/null -X POST -H "Authorization: Bearer $GH_TOKEN" \
      "https://api.github.com/repos/$GITHUB_REPOSITORY/statuses/$GITHUB_SHA" \
      -d "$(python3 -c 'import json,sys;print(json.dumps({"state":"pending","context":sys.argv[1],"description":sys.argv[2][:139]}))' "diag $GITHUB_JOB $n" "$text")"
  done
) &
watcher=$!
if [ $# = 0 ]; then set -- -count=1 -timeout 5m -skip "$SHELL_TESTS" ./internal/...; fi
go test -json -tags integration "$@" > "$out" 2>&1
code=$?
kill $watcher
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
exit $code
