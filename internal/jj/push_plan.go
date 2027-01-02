package jj

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// A push that selects rather than names (`--all`, `--tracked`, `--deleted`, or
// nothing at all) takes tags along with the bookmarks from jj 0.44: it publishes
// new ones, moves moved ones, deletes deleted ones. jj has no flag or setting
// that leaves them out. A push that names its bookmarks never takes a tag, on
// any version. So lightjj asks jj what the push would do (GitPushPlan), and then
// pushes the bookmarks jj listed, by name (PushPlan.Commands).
//
// The list is read from the dry run's text, since `git push` takes no template,
// and `bookmark list`, which does, can't say what jj would skip: a commit with
// no description, without an author, private (git.private-commits) or
// conflicted, or one outside revsets.git-push. That matters because jj refuses
// a push that names such a bookmark as a whole, where `--all` leaves that one
// out and pushes the rest (jj 0.43 on). The text changed once, in jj 0.43. When
// it does again, ParsePushPlan fails, nothing is pushed, and
// TestIntegrationGitPush_LeavesTags fails on that jj (jj-latest.yml runs it daily).

// PushNamesBookmarks reports whether flags say which bookmarks go: jj then
// pushes those and no tag. Of the flags that do, the server admits these two
// (allowedGitPushFlags, internal/api), and jj takes --all, --tracked or --deleted
// beside neither.
func PushNamesBookmarks(flags []string) bool {
	return slices.ContainsFunc(flags, func(f string) bool {
		name, _, _ := strings.Cut(f, "=")
		return name == "--bookmark" || name == "--change"
	})
}

// GitPushPlan is the push of flags as a dry run, for ParsePushPlan. What jj
// would push comes from jj itself, so that its own rules decide: the revset of a
// push that names nothing, the commits it won't push, bookmarks that are
// conflicted or untracked. ui.quiet would leave the list out.
func GitPushPlan(flags ...string) CommandArgs {
	return append(GitPush(withoutDryRun(flags)...), "--dry-run", "--color", "never", "--config", "ui.quiet=false")
}

func withoutDryRun(flags []string) []string {
	return slices.DeleteFunc(slices.Clone(flags), func(f string) bool { return f == "--dry-run" })
}

// PushPlan is what a push would do, as its dry run says.
type PushPlan struct {
	Notes   []string // what jj said before the list (warnings, hints), without what it said of tags
	Changes []string // the list, without the tags
	Tags    []string // the tags it would have pushed, as jj writes them, each once
	remotes []remotePush
}

// remotePush is the bookmarks that go to one remote. Names are as jj prints
// them: a symbol, quoted and escaped where it has to be.
type remotePush struct {
	remote    string
	bookmarks []string
	added     []string // those of bookmarks that the remote doesn't have yet
}

const (
	pushPlanHeader = "Changes to push to "
	pushPlanEnd    = "Dry-run requested, not pushing."
	pushPlanEmpty  = "Nothing changed." // jj < 0.46; later ones print only pushPlanEnd
)

var (
	planSymbol = `("(?:[^"\\]|\\.)*"|[^\s"]+)`
	// jj 0.43 on: `  bookmark: main [move forward from 1a2b to 3c4d]`
	planLine = regexp.MustCompile(`^  (bookmark|tag): ` + planSymbol + ` \[(add|move|delete) .+\]$`)
	// Before: `  Move forward bookmark main from 1a2b to 3c4d`. No tags.
	oldPlanLine = regexp.MustCompile(`^  (Add|Move \w+|Delete) bookmark ` + planSymbol + ` (?:to|from) .+$`)
	// What jj says of a tag it leaves out by itself.
	tagWarning = regexp.MustCompile(`^Warning: (?:Won't push tag|Refusing to (?:push deleted|create new remote) tag|Non-tracking remote tag|Tag) `)
)

// ParsePushPlan parses GitPushPlan's output. From the first header on, every
// line must be one it knows, else it fails and nothing may be pushed: a change
// it can't read could be a bookmark that stays behind without a word. Without a
// header, jj 0.46 on doesn't say that there is nothing to push, so a line that
// looks like a list under another header fails too.
func ParsePushPlan(output string) (PushPlan, error) {
	var plan PushPlan
	lines := strings.Split(strings.TrimRight(strings.ReplaceAll(output, "\r\n", "\n"), "\n"), "\n")
	unread := func(line string) (PushPlan, error) {
		return PushPlan{}, fmt.Errorf("Nothing was pushed: this lightjj can't read which bookmarks your version of jj would push. "+
			"You can still push a bookmark from its own row in the Git dialog (g). A newer lightjj may fix this. jj printed: %q", line)
	}
	ended, ofTag, ofWarning := false, false, false
	listLike := "" // before any header: a line that no warning accounts for, and that may head or be in a list
	for _, line := range lines {
		switch {
		case ended:
			return unread(line)
		case line == pushPlanEnd && listLike != "" && len(plan.remotes) == 0:
			return unread(listLike)
		case line == pushPlanEnd || line == pushPlanEmpty:
			ended = true
		case strings.HasPrefix(line, pushPlanHeader) && strings.HasSuffix(line, ":"):
			remote := strings.TrimSuffix(strings.TrimPrefix(line, pushPlanHeader), ":")
			if slices.ContainsFunc(plan.remotes, func(r remotePush) bool { return r.remote == remote }) {
				return unread(line)
			}
			plan.remotes = append(plan.remotes, remotePush{remote: remote})
			plan.Changes = append(plan.Changes, line)
		case len(plan.remotes) > 0:
			kind, name, action, ok := parsePlanLine(line)
			if !ok {
				return unread(line)
			}
			if kind == "tag" {
				if !slices.Contains(plan.Tags, name) {
					plan.Tags = append(plan.Tags, name)
				}
				continue
			}
			to := &plan.remotes[len(plan.remotes)-1]
			to.bookmarks = append(to.bookmarks, name)
			if action == "add" {
				to.added = append(to.added, name)
			}
			plan.Changes = append(plan.Changes, line)
		default:
			// A warning runs on in its hint and in the commit it is about.
			indented := strings.HasPrefix(line, "  ")
			if strings.HasPrefix(line, "Warning: ") {
				ofTag, ofWarning = tagWarning.MatchString(line), true
			} else if !strings.HasPrefix(line, "Hint: ") && !indented {
				ofTag, ofWarning = false, false
			}
			if !ofWarning && listLike == "" && (indented || strings.HasSuffix(line, ":")) {
				listLike = line
			}
			if !ofTag && line != "" {
				plan.Notes = append(plan.Notes, line)
			}
		}
	}
	if !ended {
		return unread(lines[len(lines)-1])
	}
	return plan, nil
}

func parsePlanLine(line string) (kind, name, action string, ok bool) {
	if m := planLine.FindStringSubmatch(line); m != nil {
		return m[1], m[2], m[3], true
	}
	if m := oldPlanLine.FindStringSubmatch(line); m != nil {
		return "bookmark", m[2], strings.ToLower(m[1]), true
	}
	return "", "", "", false
}

// PushStep is one command of PushPlan.Commands. What a Quiet one prints is of
// interest only when it fails.
type PushStep struct {
	Args  CommandArgs
	Quiet bool
}

// pushNamesBudget is the most bytes of names one push gets, about 200
// bookmarks: half of ExpectRevsetBudget, since each is an argument of its own
// here, which the SSH runner quotes one by one.
const pushNamesBudget = ExpectRevsetBudget / 2

// Commands returns what pushes the plan's bookmarks and no tag, in order, for
// the flags the plan was made from. No commands: there is nothing to push.
//
// A named bookmark that the remote doesn't have yet is refused when another
// remote tracks it, where `--all` pushes it, so those are tracked first, as the
// push would do itself. Naming a bookmark also lets jj delete it on the remote:
// a plan lists a deletion only when that was asked for (--deleted).
func (p PushPlan) Commands(flags []string) []PushStep {
	var steps []PushStep
	rest := withoutSelection(flags)
	for _, r := range p.remotes {
		remote := r.remote
		if !IsBareSymbol(remote) {
			remote = exactSymbol(remote) // only jj 0.46 on can read it; before, such a push fails
		}
		for _, batch := range batchNames(r.added) {
			args := append(CommandArgs{"bookmark", "track"}, batch...)
			steps = append(steps, PushStep{Args: append(args, "--remote", exactSymbol(r.remote)), Quiet: true})
		}
		for _, batch := range batchNames(r.bookmarks) {
			named := slices.Clone(rest)
			for _, b := range batch {
				named = append(named, "--bookmark", b)
			}
			steps = append(steps, PushStep{Args: GitPush(append(named, "--remote", remote)...)})
		}
	}
	return steps
}

// withoutSelection drops from a push's flags what the plan has answered: which
// bookmarks, and to which remotes.
func withoutSelection(flags []string) []string {
	var rest []string
	for i := 0; i < len(flags); i++ {
		switch f := flags[i]; {
		case f == "--all" || f == "--tracked" || f == "--deleted" || strings.HasPrefix(f, "--remote="):
		case f == "--remote":
			i++
		default:
			rest = append(rest, f)
		}
	}
	return rest
}

// exactSymbol is exactName for a name as jj prints it, whose quotes and escapes
// are those of a string literal already.
func exactSymbol(symbol string) string {
	if strings.HasPrefix(symbol, `"`) {
		return "exact:" + symbol
	}
	return exactName(symbol)
}

// batchNames returns names as exact patterns, in runs of at most pushNamesBudget.
func batchNames(names []string) [][]string {
	var batches [][]string
	size := 0
	for _, name := range names {
		pattern := exactSymbol(name)
		if n := len(batches); n == 0 || size+len(pattern) > pushNamesBudget {
			batches, size = append(batches, nil), 0
		}
		size += len(pattern) + len("--bookmark") + 2
		batches[len(batches)-1] = append(batches[len(batches)-1], pattern)
	}
	return batches
}
