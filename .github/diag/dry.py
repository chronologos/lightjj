"""The alias cancel script by hand: first with kill only logged, then for real."""
import os, re, subprocess, sys, time

mode = sys.argv[1]
src = open('internal/api/alias_run.go').read()
script = re.search(r"const stopAliasScript = `(.*)`\n?$", src, re.S)[1]
script = script.replace('` + jj.AliasRunKey + `', 'lightjj.alias-run')
assert '` +' not in script
run = 'r0123456789abcdef' + mode
ps = ['ps', '-A', '-ww', '-o', 'pid=', '-o', 'ppid=', '-o', 'stat=', '-o', 'args=']
victim = subprocess.Popen(['sh', '-c', 'sleep 300 & sleep 300 & wait', 'sh', 'lightjj.alias-run=' + run])
time.sleep(1)
out = open('diag-%s.txt' % mode, 'w')
print('victim', victim.pid, file=out, flush=True)
subprocess.run(ps, stdout=out)
stub = 'kill() { echo "kill $*" >> "%s/diag-%s-kills.txt"; %s; }\n' % (os.getcwd(), mode, 'command kill "$@"' if mode == 'real' else ':')
t = time.time()
r = subprocess.run(['sh', '-xc', stub + script, 'sh', run], stdout=out, stderr=subprocess.STDOUT)
print('exit', r.returncode, 'after', time.time() - t, file=out, flush=True)
subprocess.run(ps, stdout=out)
subprocess.run(['pkill', '-KILL', '-f', 'sleep 300'])
