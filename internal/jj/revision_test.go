package jj

import (
	"regexp"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPinRevision(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		// Ids as lightjj sends them (.short() = 12) and full length.
		{"kxyzwvutsrqp", "exactly(change_id(kxyzwvutsrqp), 1)"},
		{"kxyzwvutsrqpkxyzwvutsrqpkxyzwvut", "exactly(change_id(kxyzwvutsrqpkxyzwvutsrqpkxyzwvut), 1)"},
		{"0123456789ab", "exactly(commit_id(0123456789ab), 1)"},
		{"0123456789abcdef0123456789abcdef01234567", "exactly(commit_id(0123456789abcdef0123456789abcdef01234567), 1)"},
		// Not ids: symbols, revsets and short words stay as written.
		{"@", "@"},
		{"@-", "@-"},
		{"main", "main"},
		{"work", "work"},               // k–z, but a plausible bookmark name
		{"cafe", "cafe"},               // hex, likewise
		{"kxyzwvutsrq", "kxyzwvutsrq"}, // 11 characters
		{"0123456789abc-", "0123456789abc-"},
		{"connected(0123456789ab|0123456789ac)", "connected(0123456789ab|0123456789ac)"},
		{"exactly(commit_id(0123456789ab), 1)", "exactly(commit_id(0123456789ab), 1)"}, // already pinned
		{"kxyzwvutsrqpA", "kxyzwvutsrqpA"},
		{"0123456789AB", "0123456789AB"}, // jj prints ids lowercase
		{"abcdefghijkl", "abcdefghijkl"}, // mixes the two alphabets
		{"", ""},
	} {
		assert.Equal(t, tt.want, PinRevision(tt.in), tt.in)
	}
}

// As the runner reports a failed command (exit code, then jj's stderr), from
// jj 0.40 and 0.48; revision_integration_test.go checks the real one.
func TestNotOneRevision(t *testing.T) {
	for _, msg := range []string{
		"exit code 1: Error: The revset has more than the expected 1 revisions",
		"exit code 1: Error: The revset has fewer than the expected 1 revisions",
		"exit code 1: Error: The revset has fewer than the expected 1 revisions (got 0)",
	} {
		assert.True(t, NotOneRevision(msg), msg)
	}
	for _, msg := range []string{
		"",
		"exit code 1: Error: Revision `main` doesn't exist",
		"exit code 1: Error: The revset has more than the expected 2 revisions",
		"exit code 1: Error: Commit abc is immutable",
	} {
		assert.False(t, NotOneRevision(msg), msg)
	}
}

// jj 0.40 and 0.48, as the runner reports them; TestIntegrationAnnotations_IdForms
// (internal/api) checks the real ones.
func TestAmbiguousIdPrefix(t *testing.T) {
	assert.True(t, AmbiguousIdPrefix("exit code 1: Error: Change ID prefix `m` is ambiguous"))
	assert.True(t, AmbiguousIdPrefix("exit code 1: Error: Commit ID prefix `f` is ambiguous"))
	assert.False(t, AmbiguousIdPrefix(""))
	assert.False(t, AmbiguousIdPrefix("exit code 1: Error: Revision `m` doesn't exist"))
	assert.False(t, AmbiguousIdPrefix("exit code 1: Error: The revset has more than the expected 1 revisions"))
}

// Builders that take no revision: revsets (the log filter, ConflictList,
// BookmarkList — jj's meaning is the point), operation ids, names, paths, or
// nothing. IdIdentities takes an id prefix, which it always wraps in
// change_id()/commit_id() itself (TestIdIdentities).
var builderTakesNoRevision = []string{
	"BookmarkDelete", "BookmarkForget", "BookmarkList", "BookmarkListAll", "BookmarkSetToRemote",
	"BookmarkTrack", "BookmarkUntrack", "CommitWorkingCopy", "ConfigGet", "ConfigListAliases",
	"ConfigRevsetAliases", "ConflictList", "CurrentOpId", "DebugSnapshot", "Divergence", "FileLog",
	"GitFetch", "GitPushPlan", "GitRemoteList", "IdIdentities", "IndexChangedPaths", "LogGraph", "OpAt", "OpLog", "OpRestore",
	"OpRevert", "OpShow", "PollOpId", "RemoteBookmarkTargets", "RunAlias", "StaleImmutable", "TagList", "Undo", "Version",
	"WorkspaceForget", "WorkspaceList", "WorkspaceRename", "WorkspaceUpdateStale", "WorkspaceUpdateStaleAt",
}

// Every builder that takes a revision pins an id-shaped one, so no tag or
// bookmark named like the id can stand in for it. A new builder fails here
// until it is in the table below or in builderTakesNoRevision.
func TestBuilders_PinRevisionIds(t *testing.T) {
	const chg, cmt = "kxyzwvutsrqp", "0123456789ab"
	pc, pm := ChangeIdRevset(chg), CommitIdRevset(cmt)
	revs := FromIDs([]string{chg, cmt})
	describe, _ := SetDescription(chg, "m")

	pinnedIn := regexp.MustCompile(regexp.QuoteMeta(pc) + "|" + regexp.QuoteMeta(pm))

	cases := map[string]struct {
		args CommandArgs
		want []string // the pinned values, in order
	}{
		"New":                    {New(revs), []string{pc, pm}},
		"Edit":                   {Edit(chg, false), []string{pc}},
		"Split":                  {Split(chg, nil, false, ""), []string{pc}},
		"SplitWithTool":          {SplitWithTool(chg, "cfg", "m"), []string{pc}},
		"SetDescription":         {describe, []string{pc}},
		"GetDescription":         {GetDescription(cmt), []string{pm}},
		"MetaeditUpdateChangeId": {MetaeditUpdateChangeId(cmt), []string{pm}},
		"Abandon":                {Abandon(revs, false), []string{pc, pm}},
		"Diff":                   {Diff(cmt, "", "never"), []string{pm}},
		"Restore":                {Restore(chg, []string{"f"}), []string{pc}},
		"RestoreFromTo":          {RestoreFromTo(cmt, chg), []string{pm, pc}},
		"RestorePathsFromTo":     {RestorePathsFromTo(cmt, chg, []string{"f"}), []string{pm, pc}},
		"BookmarkSet":            {BookmarkSet(chg, "b"), []string{pc}},
		"BookmarkMove":           {BookmarkMove(chg, "b"), []string{pc}},
		"BookmarkAdvance":        {BookmarkAdvance(chg, "b"), []string{pc}},
		"Squash":                 {Squash(FromIDs([]string{chg}), cmt, nil, false, false, ""), []string{pc, pm}},
		"SquashLeavesOldCopies":  {SquashLeavesOldCopies(revs, cmt, []string{"f"}, false), []string{pm, pc, pm}},
		"DiffRange":              {DiffRange(cmt, chg, nil), []string{pm, pc}},
		"Rebase":                 {Rebase(FromIDs([]string{chg}), []string{cmt, chg}, "-r", "-d", RebaseOptions{}), []string{pc, pm, pc}},
		"Evolog":                 {Evolog(chg), []string{pc}},
		"GitPush":                {GitPush("--change", chg, "--change="+cmt, "--remote", "origin"), []string{pc, pm}},
		"FileShow":               {FileShow(cmt, "f", false), []string{pm}},
		"ResolveApply":           {ResolveApply(chg, "bin", "out", "f"), []string{pc}},
		"Resolve":                {Resolve(chg, "f", ":ours"), []string{pc}},
		"WorkspaceAdd":           {WorkspaceAdd("dir", "ws", cmt), []string{pm}},
		"FilesTemplate":          {FilesTemplate(cmt), []string{pm}},
		"RevisionMeta":           {RevisionMeta(cmt), []string{pm}},
		"FileLogAt":              {FileLogAt("f", cmt), []string{pm}},
		"FileList":               {FileList(cmt), []string{pm}},
		"ResolveCommitId":        {ResolveCommitId(chg), []string{pc}},
		"SnapshotIdentity":       {SnapshotIdentity(cmt), []string{pm}},
		"Identity":               {Identity(cmt), []string{pm}},
		"Parents":                {Parents(cmt), []string{pm}},
		"DiffPaths":              {DiffPaths(cmt, chg), []string{pm, pc}},
		"ChangedPaths":           {ChangedPaths(cmt), []string{pm}},
		"Lineage":                {Lineage(cmt), []string{pm}},
		"ExpectedIdentities":     {ExpectedIdentities([]Expectation{{chg, "fedcba987654"}, {cmt, "fedcba987654"}}), []string{pc, pm}},
		"HiddenAmong":            {HiddenAmong([]string{cmt, chg}, false), []string{pm, pc}},
		"MergeBase":              {MergeBase([]string{cmt, chg}, cmt), []string{pm, pc, pm}},
	}
	for _, name := range builderNames(t) {
		_, pinned := cases[name]
		assert.True(t, pinned || slices.Contains(builderTakesNoRevision, name),
			"new builder %s: if it takes a revision, pass it through PinRevision and add a row here; otherwise list it in builderTakesNoRevision", name)
	}

	for name, tt := range cases {
		var got []string
		for _, a := range tt.args {
			if a == chg || a == cmt {
				t.Errorf("%s: bare id %q in %q", name, a, tt.args)
			}
			// Whole arguments, or terms of a revset a builder composes.
			got = append(got, pinnedIn.FindAllString(a, -1)...)
		}
		assert.Equal(t, tt.want, got, name)
	}
}
