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
// pushes the bookmarks jj listed, by name (PushPart.Push).
//
// The list is read from the dry run's text, since `git push` takes no template,
// and `bookmark list`, which does, can't say what jj would skip: a commit with
// no description, without an author, private (git.private-commits) or
// conflicted, or one outside revsets.git-push. That matters because jj refuses
// a push that names such a bookmark as a whole, where `--all` leaves that one
// out and pushes the rest (jj 0.43 on). The text changed once, in jj 0.43. When
// it does again, ParsePushPlan fails, nothing is pushed, and
// TestIntegrationGitPush_LeavesTags fails on that jj (jj-latest.yml runs it daily).
//
// The push isn't made at the dry run's operation (--at-operation), which would
// keep a bookmark that is deleted here in between. Undo then no longer undoes
// the push: jj 0.48 adds an "export git refs" operation to each such push of a
// colocated repo, and any other operation in between leaves a merge, which
// `jj undo` refuses. It would also push a commit that has been rewritten since.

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
		return PushPlan{}, fmt.Errorf("this lightjj can't read which bookmarks your version of jj would push. "+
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

// PushPart is a run of a plan's bookmarks that one push names, all for one remote.
type PushPart struct{ remotePush }

// pushNamesBudget is the most bytes of names one part gets, about 200
// bookmarks: half of ExpectRevsetBudget, since each is an argument of its own
// here, which the SSH runner quotes one by one.
const pushNamesBudget = ExpectRevsetBudget / 2

// Parts returns the plan's bookmarks in the runs to push them in. No parts:
// there is nothing to push.
func (p PushPlan) Parts() []PushPart {
	var parts []PushPart
	for _, r := range p.remotes {
		size := pushNamesBudget
		for _, name := range r.bookmarks {
			if size += len(exactSymbol(name)) + len("--bookmark") + 2; size > pushNamesBudget {
				parts = append(parts, PushPart{remotePush{remote: r.remote}})
				size = 0
			}
			part := &parts[len(parts)-1]
			part.bookmarks = append(part.bookmarks, name)
			if slices.Contains(r.added, name) {
				part.added = append(part.added, name)
			}
		}
	}
	return parts
}

// Only returns what of part, one of an earlier plan's, this plan still has.
func (p PushPlan) Only(part PushPart) PushPart {
	still := PushPart{remotePush{remote: part.remote}}
	for _, r := range p.remotes {
		if r.remote != part.remote {
			continue
		}
		for _, name := range part.bookmarks {
			if slices.Contains(r.bookmarks, name) {
				still.bookmarks = append(still.bookmarks, name)
			}
			if slices.Contains(r.added, name) {
				still.added = append(still.added, name)
			}
		}
	}
	return still
}

// Bookmarks is how many bookmarks the part pushes.
func (p PushPart) Bookmarks() int { return len(p.bookmarks) }

// Adds reports whether the remote lacks some of the part's bookmarks.
func (p PushPart) Adds() bool { return len(p.added) > 0 }

// Remote is the part's remote, as jj prints it.
func (p PushPart) Remote() string { return p.remote }

// Push is the push of the part's bookmarks and no tag, for the flags the plan
// was made from. Naming a bookmark also lets jj delete it on the remote: a plan
// lists a deletion only when that was asked for (--deleted), but one that has
// been deleted here since the plan goes too.
func (p PushPart) Push(flags []string) CommandArgs {
	named := withoutSelection(flags)
	for _, name := range p.bookmarks {
		named = append(named, "--bookmark", exactSymbol(name))
	}
	remote := p.remote
	if !IsBareSymbol(remote) {
		remote = exactSymbol(remote) // only jj 0.46 on can read it; before, such a push fails
	}
	return GitPush(append(named, "--remote", remote)...)
}

// Tracking lists which remotes track the bookmarks that the part's remote
// doesn't have yet, one trackingRecord per line.
func (p PushPart) Tracking() CommandArgs {
	return p.named(CommandArgs{"bookmark", "list", "-a", "--color", "never", "--ignore-working-copy", "-T",
		`if(remote, '{"name":' ++ json(name) ++ ',"remote":' ++ json(remote) ++ ',"tracked":' ++ json(tracked) ++ ',"present":' ++ json(present) ++ "}\n")`}, p.added)
}

type trackingRecord struct {
	Name    string `json:"name"`
	Remote  string `json:"remote"`
	Tracked bool   `json:"tracked"`
	Present bool   `json:"present"` // false: tracked before the remote has it
}

// NeedTracking returns, of the bookmarks the remote doesn't have yet, those that
// jj would refuse to create by name ("Refusing to create new remote bookmark"):
// another remote tracks them, and this one doesn't. `--all` creates those too,
// so the push tracks them first. The others stay untracked until jj has pushed
// them: a tracked one goes with every later push of tracked bookmarks, also
// when this push fails.
func (p PushPart) NeedTracking(listed string) []string {
	here, elsewhere := map[string]bool{}, map[string]bool{}
	for rec := range decodeLines[trackingRecord](listed) {
		switch {
		case !rec.Tracked || rec.Remote == "git": // the colocated Git repo, which jj doesn't count either
		case rec.Remote == unquoteSymbol(p.remote):
			here[rec.Name] = true
		default:
			elsewhere[rec.Name] = true
		}
	}
	var need []string
	for _, name := range p.added {
		if bare := unquoteSymbol(name); elsewhere[bare] && !here[bare] {
			need = append(need, name)
		}
	}
	return need
}

// StillMissing returns which of tracked the part's remote is listed as tracking
// without having them: what to untrack when the push has failed. The ones that
// got there stay tracked, as jj leaves them.
func (p PushPart) StillMissing(tracked []string, listed string) []string {
	missing := map[string]bool{}
	for rec := range decodeLines[trackingRecord](listed) {
		if rec.Tracked && !rec.Present && rec.Remote == unquoteSymbol(p.remote) {
			missing[rec.Name] = true
		}
	}
	var still []string
	for _, name := range tracked {
		if missing[unquoteSymbol(name)] {
			still = append(still, name)
		}
	}
	return still
}

// Track and Untrack are for what NeedTracking and StillMissing return.
func (p PushPart) Track(names []string) CommandArgs {
	return append(p.named(CommandArgs{"bookmark", "track"}, names), "--remote", exactSymbol(p.remote))
}

func (p PushPart) Untrack(names []string) CommandArgs {
	return append(p.named(CommandArgs{"bookmark", "untrack"}, names), "--remote", exactSymbol(p.remote))
}

func (p PushPart) named(args CommandArgs, names []string) CommandArgs {
	for _, name := range names {
		args = append(args, exactSymbol(name))
	}
	return args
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

// unquoteSymbol is the name that jj prints as symbol.
func unquoteSymbol(symbol string) string { return remoteName(symbol) }

// exactSymbol is exactName for a name as jj prints it, whose quotes and escapes
// are those of a string literal already.
func exactSymbol(symbol string) string {
	if strings.HasPrefix(symbol, `"`) {
		return "exact:" + symbol
	}
	return exactName(symbol)
}
