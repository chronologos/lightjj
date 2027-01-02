package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/chronologos/lightjj/internal/jj"
)

// streamBookmarkPush is streamMutation for a push that selects rather than
// names (jj.PushNamesBookmarks): it pushes the bookmarks jj would push, and
// leaves every tag as it is on the remote, where jj 0.44 and later push tags
// too (jj.PushPlan). That takes one more jj call than the push alone, the dry
// run, and another when a bookmark is new on the remote.
func (s *Server) streamBookmarkPush(w http.ResponseWriter, r *http.Request, flags []string) {
	s.streamFrom(w, r, func(ctx context.Context) (io.ReadCloser, error) {
		plan, err := s.Runner.StreamCombined(ctx, jj.GitPushPlan(flags...))
		if err != nil {
			return nil, err
		}
		out, in := io.Pipe()
		series := &commandSeries{PipeReader: out, ended: make(chan struct{})}
		go func() {
			defer close(series.ended)
			series.err = s.pushBookmarks(ctx, in, plan, flags)
			_ = in.Close()
		}()
		return series, nil
	}, nil, nil)
}

// commandSeries is the output of several commands, one after the other, as
// StreamCombined gives one command's: Close returns how they ended, each time.
type commandSeries struct {
	*io.PipeReader
	ended chan struct{}
	err   error // read once ended is closed
}

func (c *commandSeries) Close() error {
	_ = c.PipeReader.Close()
	<-c.ended
	return c.err
}

// pushBookmarks runs what plan, a running jj.GitPushPlan, says is to be pushed,
// and writes what the user should read to w. The first command that fails ends it.
//
// The push reads the repository again. A tag set since the dry run stays all
// the same. A bookmark goes where it is by then, as with a push pressed that
// much later; one deleted since is deleted on the remote, as its own row does.
func (s *Server) pushBookmarks(ctx context.Context, w io.Writer, plan io.ReadCloser, flags []string) error {
	printed, err := readAndClose(plan)
	if err != nil {
		_, _ = w.Write(printed) // jj's own refusal, as a push without the dry run gives it
		return err
	}
	p, err := jj.ParsePushPlan(string(printed))
	if err != nil {
		return err
	}
	say := func(lines ...string) {
		for _, line := range lines {
			_, _ = fmt.Fprintln(w, line)
		}
	}
	say(p.Notes...)
	if len(p.Tags) > 0 {
		say("lightjj pushes only bookmarks. jj by itself would also have changed these tags on the remote: " + listSome(p.Tags, 10))
	}
	steps := p.Commands(flags)
	if len(steps) == 0 {
		say("Nothing changed.")
		return nil
	}
	if slices.Contains(flags, "--dry-run") {
		say(p.Changes...)
		say("Dry-run requested, not pushing.")
		return nil
	}
	for _, step := range steps {
		rc, err := s.Runner.StreamCombined(ctx, step.Args)
		if err != nil {
			return err
		}
		if !step.Quiet {
			_, readErr := io.Copy(w, rc)
			if err := errors.Join(rc.Close(), readErr); err != nil {
				return err
			}
			continue
		}
		if printed, err := readAndClose(rc); err != nil {
			_, _ = w.Write(printed)
			return err
		}
	}
	return nil
}

// readAndClose reads a command's output to its end; the error is how it ended.
func readAndClose(rc io.ReadCloser) ([]byte, error) {
	out, readErr := io.ReadAll(rc)
	return out, errors.Join(rc.Close(), readErr)
}

// listSome joins at most limit names, and counts the rest: a fetch from another
// remote can bring hundreds of tags.
func listSome(names []string, limit int) string {
	if len(names) <= limit {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:limit], ", "), len(names)-limit)
}
