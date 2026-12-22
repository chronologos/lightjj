#!/bin/bash
# Some tests many times, each round as a first step has it: new copies of the test
# programs, started together with those of the other packages. By turns without
# (one) and with (two) script.patch.
out=$RUNNER_TEMP/again; mkdir -p "$out"
for p in jj runner parser; do go test -tags integration -c -o "$out/$p" ./internal/$p || exit 1; done
go test -tags integration -c -o "$out/two" ./internal/api || exit 1
git apply -R ../.github/diag/script.patch || exit 1
go test -tags integration -c -o "$out/one" ./internal/api || exit 1
end=$(($(date +%s) + ${1:-480}))
n=0
while [ "$(date +%s)" -lt $end ]; do
  n=$((n + 1)); d=$out/$n; mkdir "$d"
  v=one; [ $((n % 2)) = 0 ] && v=two
  for p in $v jj runner parser; do cp "$out/$p" "$d/$p.test"; done
  for p in jj runner parser; do (cd internal/$p && "$d/$p.test" -test.skip "$SHELL_TESTS" > /dev/null 2>&1) & done
  (cd internal/api && "$d/$v.test" -test.run 'TestStream|TestHandle|TestIntegrationLog' > /dev/null 2>&1) &
  (cd internal/api && "$d/$v.test" -test.v -test.timeout 170s -test.count=3 -test.run 'TestIntegration_Alias_(Cancel|CancelFinished|CancelStrays|CancelStubbornStray|CancelLateChild)$' > "$d/log" 2>&1)
  grep -E '^ *--- (PASS|FAIL)' "$d/log" | sed -E "s/ \([0-9.]+s\)//; s/^ */$v /" >> "$out/all"
  if grep -q -- '--- FAIL' "$d/log"; then
    echo "ROUND $n $v"
    grep -E '^ *--- FAIL' "$d/log"
    grep -oE '[a-z_]+_test\.go:[0-9]+$' "$d/log" | sort | uniq -c
    grep -oE '"code":"[a-z_]+"' "$d/log" | sort | uniq -c
    grep -oE 'Should be empty, but was .*|no pid, only .*' "$d/log" | sed -E "s#/[^ ]*/#…/#g" | cut -c1-300
  fi
  wait
  rm -rf "$d"
done
echo "ROUNDS $n"; sort "$out/all" | uniq -c
