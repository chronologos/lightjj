# Adds notes to the alias Cancel and its test, into the file $TRACE: a time, the
# place, ids and counts. Only for this branch's runs.
import re
p = 'internal/api/alias_run.go'
s = open(p).read()
def sub(a, b, n=1):
    global s
    assert s.count(a) == n, (a, s.count(a))
    s = s.replace(a, b)
sub('	out, err := s.Runner.RunRaw(ctx, []string{"sh", "-c", stopAliasScript, "sh", id})\n',
    '	tr("stop begin")\n	out, err := s.Runner.RunRaw(ctx, []string{"sh", "-c", stopAliasScript, "sh", id})\n'
    '	tr("stop end out=%d err=%v ctx=%v finished=%v", len(out), code(err), ctx.Err() != nil, strings.TrimSpace(string(out)) == aliasFinished)\n')
sub('signal() { kill -s $1 -- ${group:+-$group} $single 2>/dev/null; }',
    'n() { echo $#; }\nsay() { echo "$(date +%T) $* all=$(n $all) rest=$(n $rest) single=$(n $single) group=$group" >> "$TRACE"; }\n'
    'signal() { kill -s $1 -- ${group:+-$group} $single 2>/dev/null; say "signal $1 answer $?"; }')
sub('while look; [ -z "$all" ]; do', 'while look; say look; [ -z "$all" ]; do')
sub('while look; [ -n "$all" ]; do', 'while look; say again; [ -n "$all" ]; do')
open(p, 'w').write(s)
open('internal/api/trace_diag.go', 'w').write('''package api

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"time"
)

func tr(f string, a ...any) {
	h, err := os.OpenFile(os.Getenv("TRACE"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer h.Close()
	fmt.Fprintf(h, "%s %s\\n", time.Now().Format("15:04:05.000"), fmt.Sprintf(f, a...))
}

func code(err error) string {
	if err == nil {
		return "0"
	}
	var x *exec.ExitError
	if errors.As(err, &x) {
		return x.ProcessState.String()
	}
	if m := regexp.MustCompile(`exit status \\d+|signal: \\w+`).FindString(err.Error()); m != "" {
		return m
	}
	return "other"
}

// where notes the lines of this repository that wait, and the numbers of the
// processes in the given groups or with the given ids.
func where(ids ...int) {
	b := make([]byte, 1<<20)
	b = b[:runtime.Stack(b, true)]
	at := regexp.MustCompile(`internal/(?:api|runner)/[a-z_]+\\.go:\\d+`)
	for _, g := range strings.Split(string(b), "\\n\\n") {
		if m := at.FindAllString(g, 6); m != nil {
			tr("waits %s", strings.Join(m, " < "))
		}
	}
	out, _ := exec.Command("ps", "-A", "-o", "pid=,ppid=,pgid=,stat=").Output()
	up := map[string][]string{}
	for _, l := range strings.Split(string(out), "\\n") {
		if f := strings.Fields(l); len(f) >= 4 {
			up[f[0]] = f
		}
	}
	for _, id := range ids {
		for p, n := fmt.Sprint(id), 0; up[p] != nil && p != "1" && n < 9; p, n = up[p][1], n+1 {
			tr("process %s", strings.Join(up[p], " "))
		}
		tr("-")
	}
}
''')
p = 'internal/api/alias_integration_test.go'
s = open(p).read()
i = s.index('func TestIntegration_Alias_Cancel(')
j = s.index('\n}\n', i)
b = s[i:j]
def put(a, c, before=False):
    global b
    assert b.count(a) == 1, a
    b = b.replace(a, c + a if before else a + c)
put('			r, _ := aliasRepo(t, map[string]string{"wait": waitAlias})\n', '			tr("test begin %s", mode)\n', True)
put('			start := time.Now()\n', '			tr("a %d b %d", child, other)\n			late := time.AfterFunc(8*time.Second, func() { tr("8 s"); where(child, other) })\n			t.Cleanup(func() { late.Stop() })\n')
put('			require.Equal(t, http.StatusOK, w.Code, w.Body.String())\n', '			tr("answer %d a %v b %v", w.Code, alive(child), alive(other))\n')
put('			assert.Less(t, time.Since(start), 10*time.Second)\n', '			tr("stream over, code %v", done["code"])\n', True)
put('			assert.Equal(t, http.StatusNotFound, w.Code, "it has ended")\n', '			tr("second answer %d", w.Code)\n')
put('			t.Cleanup(hs.Close)\n', '')
b = b.replace('			t.Cleanup(hs.Close)\n', '			t.Cleanup(func() { tr("close begin"); hs.Close(); tr("close end") })\n')
s = s[:i] + b + s[j:]
open(p, 'w').write(s)
