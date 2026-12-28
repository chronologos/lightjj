package runner

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lostSSH runs the remote's command to its end and then, if the remote's jj
// asked for it with the file "lose", ends as ssh does when the connection broke
// meanwhile. sshd sends no status for a command that a signal ended, and ssh
// exits with 255 then too.
const lostSSH = `#!/bin/sh
[ "$1" != -G ] || exit 0
cd "$LIGHTJJ_TEST_DIR" || exit
if [ -e refuse ]; then echo 'ssh: connect to host example port 22: Connection refused' >&2; exit 255; fi
if [ -e early ]; then exit 255; fi
for last; do :; done
echo 'rc file says hi'
PATH=$LIGHTJJ_TEST_DIR:$PATH perl -e '$s = system {"sh"} "sh", "-c", $ARGV[0]; exit($s & 127 ? 255 : $s >> 8)' "$last"
s=$?
if [ -e lose ]; then cat lose >&2; exit 255; fi
exit $s
`

func TestSSHRunner_ConnectionLost(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in ssh is a shell script")
	}
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("the stand-in ssh needs perl: sh can't tell a signal from an exit status")
	}
	const lost = "SSH connection to example lost — the operation may still be running or have completed (check the log)"
	for _, tt := range []struct {
		name, jj string // the remote's jj, as lines of sh
		file     string // what makes ssh itself fail (lostSSH), before the command
		out      string // what the command printed, if it worked
		says     string // else: in RunForMutation's error
		status   string // and the error of the stream's Close
		lost     bool
	}{
		{name: "works", jj: "echo one; echo two", out: "one\ntwo"},
		{name: "works and prints nothing", jj: ":"},
		{name: "prints the start line itself", jj: "echo lightjj-started; echo x", out: "lightjj-started\nx"},
		{name: "fails", jj: "echo 'Error: no' >&2; exit 1", says: "exit code 1: Error: no", status: "exit status 1"},
		{name: "fails, saying so on stdout", jj: "echo no; exit 2", says: "exit code 2: rc file says hi\nno", status: "exit status 2"},
		{name: "jj's internal error", jj: "echo 'Internal error: boom' >&2; exit 255", says: "exit code 255: Internal error: boom", status: "exit status 255"},
		{name: "killed", jj: "kill -9 $$", says: "exit code 137", status: "exit status 137"},
		{name: "never opened", file: "refuse", says: "exit code 255: ssh: connect to host example port 22: Connection refused", status: "exit status 255"},
		{name: "went silent", jj: ": > lose", says: lost, status: lost, lost: true},
		{name: "went silent after some output", jj: "echo 'Error: x' >&2; : > lose", says: lost, status: lost, lost: true},
		{name: "closed", jj: "echo 'Connection to example closed by remote host.' > lose", says: lost, status: lost, lost: true},
		{name: "never opened, and ssh says nothing", file: "early", says: "exit code 255", status: "exit status 255"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("LIGHTJJ_TEST_DIR", dir)
			write := func(name, content string) {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o755))
			}
			write("ssh", lostSSH)
			write("jj", "#!/bin/sh\n"+tt.jj+"\n")
			r := NewSSHRunner("example", dir)
			r.local.Binary = filepath.Join(dir, "ssh")
			ctx := context.Background()
			require.NoError(t, r.checkShell(ctx))
			if tt.file != "" {
				write(tt.file, "")
			}
			works := tt.says == "" && tt.status == ""

			stdout, _, err := r.RunForMutation(ctx, []string{"new"}, "")
			if works {
				require.NoError(t, err)
				assert.Equal(t, strings.TrimSuffix("rc file says hi\n"+tt.out, "\n"), string(stdout))
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.says)
				assert.NotContains(t, err.Error(), "lightjj-started")
			}
			assert.Equal(t, tt.lost, ConnectionLost(err))

			_ = os.Remove(filepath.Join(dir, "lose"))
			stdout, err = RunRawMutation(ctx, r, []string{"jj", "workspace", "update-stale"})
			if works {
				require.NoError(t, err)
				assert.Equal(t, strings.TrimSuffix("rc file says hi\n"+tt.out, "\n"), string(stdout))
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.says)
			}
			assert.Equal(t, tt.lost, ConnectionLost(err))

			_ = os.Remove(filepath.Join(dir, "lose"))
			rc, err := r.StreamCombined(ctx, []string{"git", "fetch"})
			require.NoError(t, err)
			b, err := io.ReadAll(rc)
			require.NoError(t, err)
			err = rc.Close()
			if works {
				require.NoError(t, err)
				assert.Equal(t, strings.TrimSuffix("rc file says hi\n"+tt.out, "\n"), strings.TrimSuffix(string(b), "\n"))
			} else {
				require.EqualError(t, err, tt.status)
				assert.NotContains(t, string(b), "lightjj-started")
			}
			assert.Equal(t, tt.lost, ConnectionLost(err))
			assert.Equal(t, err, rc.Close(), "Close is idempotent")
		})
	}
}

// The start line is taken out of the stream however it arrives, nothing else
// is, and what comes before it isn't held back.
func TestAnnouncedStream(t *testing.T) {
	broke := errors.New("broke")
	for _, tt := range []struct {
		name, in, want string
		started        bool
	}{
		{"first", startedLine + "a\nb", "a\nb", true},
		{"after an rc file's output", "hi\nlight" + startedLine + "a", "hi\nlighta", true},
		{"only the first", startedLine + "a" + startedLine, "a" + startedLine, true},
		{"nothing after it", startedLine, "", true},
		{"cut short", "hi\nlightjj-star", "hi\nlightjj-star", false},
		{"never", "lightjj\nlightjj-started", "lightjj\nlightjj-started", false},
		{"empty", "", "", false},
	} {
		for _, wrap := range []func(io.Reader) io.Reader{
			func(r io.Reader) io.Reader { return r },
			iotest.OneByteReader, iotest.HalfReader, iotest.DataErrReader,
		} {
			t.Run(tt.name, func(t *testing.T) {
				in := wrap(io.MultiReader(strings.NewReader(tt.in), iotest.ErrReader(broke)))
				s := &announcedStream{ReadCloser: io.NopCloser(in)}
				out, err := io.ReadAll(iotest.OneByteReader(s))
				assert.Equal(t, tt.want, string(out))
				assert.Equal(t, broke, err)
				assert.Equal(t, tt.started, s.started.Load())
			})
		}
	}

	pr, pw := io.Pipe()
	s := &announcedStream{ReadCloser: pr}
	go func() { _, _ = pw.Write([]byte("hi\n")) }()
	b := make([]byte, 10)
	n, err := s.Read(b)
	require.NoError(t, err)
	assert.Equal(t, "hi\n", string(b[:n]))
}

type closeFunc struct {
	io.Reader
	close func() error
}

func (c closeFunc) Close() error { return c.close() }

// A stream whose context has ended is closed while it may still be read: the
// race detector fails this if the two share more than they may.
func TestAnnouncedStream_CloseDuringRead(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh")
	}
	exit255 := exec.Command("sh", "-c", "exit 255").Run()
	pr, pw := io.Pipe()
	s := &announcedStream{host: "example", ReadCloser: closeFunc{pr, func() error {
		_ = pr.Close()
		return exit255
	}}}
	read := make(chan struct{})
	go func() {
		defer close(read)
		_, _ = io.Copy(io.Discard, s)
	}()
	_, err := pw.Write([]byte(startedLine)) // back once the reader has it, noted or not
	require.NoError(t, err)
	_ = s.Close()
	<-read
	assert.True(t, ConnectionLost(s.Close()))
}

// A script that signals its own process group (an alias's `kill 0`) ends by
// itself, not with the connection, under a login shell that becomes the command
// it runs, as macOS's and most Linux accounts' do.
func TestSSHRunner_ConnectionKept_GroupSignal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in ssh is a shell script")
	}
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("the stand-in ssh needs perl, for a session of the command's own")
	}
	shells := shellsToTest([]string{"bash", "zsh"}, "")
	if len(shells) == 0 {
		t.Skip("neither bash nor zsh is installed")
	}
	for name, shell := range shells {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("LIGHTJJ_TEST_DIR", dir)
			t.Setenv("LIGHTJJ_LOGIN_SHELL", shell)
			for name, script := range map[string]string{
				"ssh": `[ "$1" != -G ] || exit 0
for last; do :; done
PATH=$LIGHTJJ_TEST_DIR:$PATH exec perl -MPOSIX -e '
	$pid = fork; if (!$pid) { POSIX::setsid(); exec $ENV{LIGHTJJ_LOGIN_SHELL}, "-c", $ARGV[0] }
	waitpid $pid, 0; exit($? & 127 ? 255 : $? >> 8)' "$last"`,
				"jj": "echo cleaning up; trap 'exit 3' TERM; kill 0; exit 4",
			} {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755))
			}
			r := NewSSHRunner("example", dir)
			r.local.Binary = filepath.Join(dir, "ssh")
			_, _, err := r.RunForMutation(context.Background(), []string{"new"}, "")
			assert.EqualError(t, err, "exit code 3: cleaning up")
			rc, err := r.StreamCombined(context.Background(), []string{"mark"})
			require.NoError(t, err)
			_, _ = io.Copy(io.Discard, rc)
			assert.EqualError(t, rc.Close(), "exit status 3")
		})
	}
}
