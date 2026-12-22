import sys
p = 'internal/api/alias_run.go'
s = open(p).read()
stop = '    kill -STOP $held 2>/dev/null\n    was=$moving\n'
assert s.count(stop) == 1
if sys.argv[1] == 'note':
    new = '    "%s" "$held" 2>/dev/null\n' % sys.argv[2] + stop
else:
    new = '    was=\n'
open(p, 'w').write(s.replace(stop, new))
