# How ps lists a program that is just ending: counts of its state and of what it
# shows as the program's arguments.
use strict; use POSIX ':sys_wait_h';
my $end = time + shift; my $go = "$ENV{RUNNER_TEMP}/go.$$"; my (%n, $rounds);
while (time < $end) {
  $rounds++; unlink $go;
  my $pid = fork;
  if (!$pid) { setpgrp; exec 'sh', '-c', "while [ ! -e '$go' ]; do :; done", 'MARK'; }
  select undef, undef, undef, 0.03;
  my @ps; for my $i (1 .. 3) { my $p = fork; if (!$p) { open STDOUT, '>', "$go.$i"; select undef, undef, undef, 0.004 * ($i - 1); exec qw(ps -A -ww -o pid= -o ppid= -o pgid= -o stat= -o args=); } $ps[$i - 1] = $p; }
  select undef, undef, undef, rand 0.04;
  open my $f, '>', $go; close $f;
  waitpid $pid, 0; waitpid $_, 0 for @ps;
  for my $i (1 .. 3) {
    open my $h, '<', "$go.$i";
    while (<$h>) {
      my @c = split ' ', $_, 5; next unless $c[0] == $pid;
      my $a = $c[4] // ''; chomp $a;
      $n{"state $c[3], " . ($a =~ /MARK/ ? 'arguments' : $a =~ /^[\[(]\S+[\])]/ ? 'a name in brackets' : $a eq '' ? 'nothing' : 'something else')}++;
    }
  }
}
print "ENDING PROGRAMS, $rounds of them\n"; printf "%6d %s\n", $n{$_}, $_ for sort keys %n;
