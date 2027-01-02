package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/chronologos/lightjj/internal/runner"
)

// streamBookmarkPush is streamMutation for a push that selects rather than
// names (jj.PushNamesBookmarks): it pushes the bookmarks jj would push, and
// leaves every tag as it is on the remote, where jj 0.44 and later push tags
// too (jj.PushPlan). That takes one more jj call than the push alone, the dry
// run, another when a bookmark is new on the remote, and a third when another
// remote tracks that one.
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
// and writes what the user should read to w, its failure included. The first
// command that fails ends it.
//
// The push reads the repository again. A tag set since the dry run stays all
// the same. A bookmark goes where it is by then, as with a push pressed that
// much later; one deleted since is deleted on the remote, as its own row does
// (push_plan.go says why jj isn't told to push what the dry run saw). So that
// this can't last long, each part of a long push has a dry run of its own.
func (s *Server) pushBookmarks(ctx context.Context, w io.Writer, plan io.ReadCloser, flags []string) error {
	p, err := readPlan(w, plan, "Nothing was pushed")
	if err != nil {
		return err
	}
	say := func(lines ...string) {
		for _, line := range lines {
			_, _ = fmt.Fprintln(w, line)
		}
	}
	parts := p.Parts()
	if len(p.Tags) > 0 && len(parts) == 0 { // a warning, and the first, is what the page shows
		say("Warning: Nothing was pushed: only tags differ, and lightjj pushes only bookmarks. jj by itself would have changed these on the remote: " + listSome(p.Tags, 10))
	}
	say(p.Notes...)
	if len(parts) == 0 {
		if len(p.Tags) == 0 {
			say("Nothing changed.")
		}
		return nil
	}
	if len(p.Tags) > 0 {
		say("lightjj pushes only bookmarks. jj by itself would also have changed these tags on the remote: " + listSome(p.Tags, 10))
	}
	if slices.Contains(flags, "--dry-run") {
		say(p.Changes...)
		say("Dry-run requested, not pushing.")
		return nil
	}
	pushed, all := 0, 0
	for _, part := range parts {
		all += part.Bookmarks()
	}
	for i, part := range parts {
		if i > 0 {
			part, err = s.stillToPush(ctx, w, part, flags)
		}
		if err == nil && part.Bookmarks() > 0 {
			err = s.pushPart(ctx, w, part, flags)
		}
		if err != nil {
			if pushed > 0 {
				err = tell(w, err, fmt.Sprintf("Before that, %d of %d bookmarks were pushed.", pushed, all))
			}
			return err
		}
		pushed += part.Bookmarks()
	}
	return nil
}

// readPlan reads a running jj.GitPushPlan to its end. unread is what a plan that
// can't be read means for the push.
func readPlan(w io.Writer, plan io.ReadCloser, unread string) (jj.PushPlan, error) {
	printed, err := readAndClose(plan)
	if err != nil {
		_, _ = w.Write(printed) // jj's own refusal, as a push without the dry run gives it
		return jj.PushPlan{}, err
	}
	p, err := jj.ParsePushPlan(string(printed))
	if err != nil {
		_, _ = fmt.Fprintf(w, "Error: %s: %s\n", unread, err)
	}
	return p, err
}

// stillToPush is part as a new dry run has it: without a bookmark that has been
// deleted or renamed here while the parts before it were pushed.
func (s *Server) stillToPush(ctx context.Context, w io.Writer, part jj.PushPart, flags []string) (jj.PushPart, error) {
	plan, err := s.Runner.StreamCombined(ctx, jj.GitPushPlan(flags...))
	if err != nil {
		return part, failed(w, err)
	}
	p, err := readPlan(w, plan, "The push stopped")
	return p.Only(part), err
}

// pushPart pushes part, tracking first what jj wouldn't create otherwise. When
// the push fails, that tracking is taken back, or a later push of tracked
// bookmarks would publish what this one left here.
func (s *Server) pushPart(ctx context.Context, w io.Writer, part jj.PushPart, flags []string) error {
	var tracked []string
	if part.Adds() {
		listed, err := s.Runner.Run(ctx, part.Tracking())
		if err != nil {
			return failed(w, err)
		}
		tracked = part.NeedTracking(string(listed))
	}
	err := s.trackAndPush(ctx, w, part, tracked, flags)
	if err == nil || len(tracked) == 0 {
		return err
	}
	if runner.ConnectionLost(err) { // the push may run on there, and get through: then they belong tracked
		return tell(w, err, stillTracked(true, tracked, part))
	}
	// Also once ctx has ended the push.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), untrackTimeout)
	defer cancel()
	listed, untrackErr := s.Runner.Run(ctx, part.Tracking())
	if untrackErr == nil {
		if tracked = part.StillMissing(tracked, string(listed)); len(tracked) > 0 {
			untrackErr = s.runQuietly(ctx, part.Untrack(tracked))
		}
	}
	if untrackErr != nil {
		_, _ = fmt.Fprintln(w, untrackErr)
		// Error: so that the page shows this line.
		return tell(w, err, "Error: The push failed. "+stillTracked(runner.ConnectionLost(untrackErr), tracked, part))
	}
	return err
}

func (s *Server) trackAndPush(ctx context.Context, w io.Writer, part jj.PushPart, track, flags []string) error {
	if len(track) > 0 {
		if err := s.runQuietly(ctx, part.Track(track)); err != nil {
			return failed(w, err)
		}
	}
	rc, err := s.Runner.StreamCombined(ctx, part.Push(flags))
	if err != nil {
		return failed(w, err)
	}
	_, readErr := io.Copy(w, rc)
	return errors.Join(rc.Close(), readErr)
}

// untrackTimeout is how long taking the tracking back may take.
const untrackTimeout = 30 * time.Second

// stillTracked says what tracking a failed push left, or may have left. Short,
// since the page shows 300 characters of an error.
func stillTracked(may bool, names []string, part jj.PushPart) string {
	are, they, them := "is still", "it is", "it"
	if len(names) > 1 {
		are, they, them = "are still", "they are", "them"
	}
	if may {
		are = "may now be"
	}
	return fmt.Sprintf("%s %s marked as tracked on %s: unless %s there, p or Push tracked would publish %s. To stop that: jj bookmark untrack NAME --remote %s",
		listSome(names, 3), are, part.Remote(), they, them, part.Remote())
}

// tell adds text to what the user reads of err: at the end, after a lost
// connection too, which streamFrom reports below all output.
func tell(w io.Writer, err error, text string) error {
	if runner.ConnectionLost(err) {
		return fmt.Errorf("%w. %s", err, text)
	}
	_, _ = fmt.Fprintln(w, text)
	return err
}

// failed writes an err that no command has printed, since streamFrom reports
// the output alone when there is some.
func failed(w io.Writer, err error) error {
	if !runner.ConnectionLost(err) {
		_, _ = fmt.Fprintln(w, err)
	}
	return err
}

// runQuietly runs a command whose output matters only when it fails: it is the
// error's text then.
func (s *Server) runQuietly(ctx context.Context, args []string) error {
	rc, err := s.Runner.StreamCombined(ctx, args)
	if err != nil {
		return err
	}
	printed, err := readAndClose(rc)
	if text := strings.TrimSpace(string(printed)); err != nil && text != "" && !runner.ConnectionLost(err) {
		return errors.New(text)
	}
	return err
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
