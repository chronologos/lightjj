#!/bin/bash
# One test many times, each round as a first step has it: new copies of the test
# programs, started together with those of the other packages.
out=$RUNNER_TEMP/again; mkdir -p "$out"
export TRACE=$out/trace.txt
for p in api jj runner parser; do go test -tags integration -c -o "$out/$p" ./internal/$p || exit 1; done
end=$(($(date +%s) + ${1:-480}))
n=0; bad=0
while [ "$(date +%s)" -lt $end ]; do
  n=$((n + 1)); d=$out/$n; mkdir "$d"
  for p in api jj runner parser; do cp "$out/$p" "$d/$p.test"; done
  : > "$TRACE"
  for p in jj runner parser; do (cd internal/$p && "$d/$p.test" -test.skip "$SHELL_TESTS" > /dev/null 2>&1) & done
  (cd internal/api && "$d/api.test" -test.run 'TestStream|TestHandle|TestIntegrationLog' > /dev/null 2>&1) &
  if ! (cd internal/api && "$d/api.test" -test.v -test.timeout 150s -test.count=8 -test.run 'TestIntegration_Alias_Cancel$' > "$d/log" 2>&1); then
    bad=$((bad + 1))
    echo "ROUND $n"
    grep -E '^ *--- FAIL' "$d/log"
    grep -oE '[a-z_]+_test\.go:[0-9]+$' "$d/log" | sort | uniq -c
    grep -oE 'Should be empty, but was .*|no pid, only .*' "$d/log" | sed -E "s#/[^ ]*/#…/#g" | cut -c1-300
    [ $bad -gt 3 ] || tail -60 "$TRACE"
  fi
  wait
  rm -rf "$d"
done
echo "ROUNDS $n, 8 times each, with a failure: $bad"
