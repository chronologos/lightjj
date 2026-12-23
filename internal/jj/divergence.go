package jj

// DivergenceEntry is one commit in the divergence classification dataset.
// Emitted for every mutable divergent commit AND their descendants (the
// descendants may be non-divergent — they're the visible-head pins like
// automated warm-merges that keep a stale stack alive). See docs/jj-divergence.md.
//
// Separate from Commit: we need ParentChangeIds + WCReachable + IsWorkingCopy
// for classification, but Commit is the hot-path struct for LogGraph and
// shouldn't grow fields that only the divergence panel uses. CommitterTs
// deliberately absent — structurally inverted for --at-op (stamps now()), see
// docs §"Failed heuristics". Don't add it back.
type DivergenceEntry struct {
	ChangeId        string   `json:"change_id"`
	CommitId        string   `json:"commit_id"`
	Divergent       bool     `json:"divergent"`
	ChangeOffset    *int     `json:"change_offset"` // jj's /N for this copy (Commit.ChangeOffset); null when not divergent
	ParentCommitIds []string `json:"parent_commit_ids"`
	ParentChangeIds []string `json:"parent_change_ids"`
	WCReachable     bool     `json:"wc_reachable"`     // contained_in("::working_copies()") — see doc for tautology guard
	AnyWorkingCopy  bool     `json:"any_working_copy"` // SOME workspace's @ IS this commit (is_working_copy is this one's) — Keep holds an empty descendant up on it, not on wc_reachable (buildKeepPlan)
	Bookmarks       []string `json:"bookmarks"`
	Description     string   `json:"description"`
	Empty           bool     `json:"empty"`           // for descendant confirm: non-empty prompt; empty ones abandon silently, or rebase if something hangs on them
	IsWorkingCopy   bool     `json:"is_working_copy"` // @ IS this commit — tautology guard: if true anywhere in group, strip liveVersion hint

	// ParentDescriptions: each parent's first description line, aligned with
	// ParentCommitIds like ParentChangeIds. The Keep confirm names where
	// "Abandon anyway" moves the work on top (DivergencePanel); those commits
	// are parents of these entries, mostly outside the revset.
	ParentDescriptions []string `json:"parent_descriptions"`
}

// divergenceTemplate emits one JSON object per commit (the json() template
// rule, CLAUDE.md); the keys are DivergenceEntry's tags. The \x1F-positional
// template this replaced DROPPED any commit whose first description line held a
// \x1F (git accepts one), so the panel classified the group without it.
//
// any_working_copy is the working_copies() REVSET, not the commit's
// working_copies keyword: that one lists workspace names only in a repo with
// two or more workspaces (empty in a single-workspace repo, jj 0.40–0.48).
//
// local_bookmarks.map(|b| b.name()) strips @origin tracking and * ahead-marker;
// json() of a name is the bare name, never jj's quoted display form.
//
// Full commit_id (not .short()) — these IDs flow into jj abandon/rebase via
// buildKeepPlan → executeKeepPlan. A short prefix is jj's disambiguating
// minimum AT TEMPLATE TIME; new commits between fetch and Keep can make it
// ambiguous. Parent commit_ids must match for the Set comparison in
// classify()'s descendant filter, so they're full too. change_id stays .short():
// the grouping key, and, for a non-divergent commit an earlier step of a Keep
// rewrote, the name a later step uses (keepSteps, divergence.ts) — jj resolves
// it as the log's ids, so an ambiguous prefix fails instead of picking one.
const divergenceTemplate = `'{"change_id":' ++ json(change_id.short()) ++ ` +
	`',"commit_id":' ++ json(stringify(commit_id)) ++ ` +
	`',"divergent":' ++ json(divergent) ++ ` +
	`',"change_offset":' ++ if(divergent, json(change_offset), "null") ++ ` +
	`',"parent_commit_ids":[' ++ parents.map(|p| json(stringify(p.commit_id()))).join(",") ++ ` +
	`'],"parent_change_ids":[' ++ parents.map(|p| json(p.change_id().short())).join(",") ++ ` +
	`'],"parent_descriptions":[' ++ parents.map(|p| json(p.description().first_line())).join(",") ++ ` +
	`'],"wc_reachable":' ++ json(self.contained_in("::working_copies()")) ++ ` +
	`',"any_working_copy":' ++ json(self.contained_in("working_copies()")) ++ ` +
	`',"bookmarks":[' ++ local_bookmarks.map(|b| json(b.name())).join(",") ++ ` +
	`'],"description":' ++ json(description.first_line()) ++ ` +
	`',"empty":' ++ json(empty) ++ ` +
	`',"is_working_copy":' ++ json(current_working_copy) ++ ` +
	`'}' ++ "\n"`

// Divergence returns args for the classification log call. Revset captures
// mutable divergent commits and their descendants (provably also mutable:
// immutable = ::immutable_heads(), so a mutable commit's descendants can't
// be ancestors of immutable heads). Descendants are the collateral (bookmark
// conflicts live on the divergent commits themselves, pinning children live
// above them).
//
// --no-graph: we build the graph client-side from parent_ids; jj's ASCII
// gutter would just get in the way.
func Divergence() CommandArgs {
	return []string{
		"log",
		"-r", "(divergent() & mutable())::",
		"--no-graph",
		"--color", "never",
		"--ignore-working-copy",
		"-T", divergenceTemplate,
	}
}

// ParseDivergence parses Divergence() output. Order is jj's index emission
// order — DO NOT sort: the panel's columns follow it, so they read in ascending
// /N. The number itself is change_offset, not the position: the revset leaves
// out immutable and hidden copies, which jj counts too.
// Lines that don't decode, or carry no ids, are skipped.
func ParseDivergence(output string) []DivergenceEntry {
	entries := []DivergenceEntry{}
	for e := range decodeLines[DivergenceEntry](output) {
		if e.ChangeId == "" || e.CommitId == "" {
			continue
		}
		e.ParentCommitIds = nonNil(e.ParentCommitIds)
		e.ParentChangeIds = nonNil(e.ParentChangeIds)
		e.ParentDescriptions = nonNil(e.ParentDescriptions)
		e.Bookmarks = nonNil(e.Bookmarks)
		entries = append(entries, e)
	}
	return entries
}

// StaleImmutableEntry is one commit in the stale-immutable detection dataset.
// These are immutable divergent commits — force-push leftovers from other
// machines that jj keeps as divergent copies of commits that have since been
// rewritten upstream.
type StaleImmutableEntry struct {
	ChangeId        string   `json:"change_id"`
	CommitId        string   `json:"commit_id"`
	LocalBookmarks  []string `json:"local_bookmarks"`
	RemoteBookmarks []string `json:"remote_bookmarks"`
	// IsHead = no visible children. The cleanup action runs `jj abandon
	// --ignore-immutable`, which rebases all descendants onto the abandoned
	// commit's parent — catastrophic when the stale copy is an ancestor of
	// real history (issue #21). Only leaf abandons are safe.
	IsHead      bool   `json:"is_head"`
	Description string `json:"description"`
}

// One JSON object per commit (the json() template rule, CLAUDE.md); the keys
// are StaleImmutableEntry's tags. Full commit_id (not .short()) — these IDs
// flow into jj abandon -r via the cleanup path. Short prefixes risk ambiguity
// in large repos. change_id stays .short() since it's display-only (the
// grouping key, never used in commands). Remote bookmarks are display strings
// in jj's own `name@remote` form (stringify keeps its quoting of names that
// need it, so the `@` that splits them stays unambiguous).
const staleImmutableTemplate = `'{"change_id":' ++ json(change_id.short()) ++ ` +
	`',"commit_id":' ++ json(stringify(commit_id)) ++ ` +
	`',"local_bookmarks":[' ++ local_bookmarks.map(|b| json(b.name())).join(",") ++ ` +
	`'],"remote_bookmarks":[' ++ remote_bookmarks.map(|b| json(stringify(b.name() ++ "@" ++ b.remote()))).join(",") ++ ` +
	`'],"is_head":' ++ json(self.contained_in("visible_heads()")) ++ ` +
	`',"description":' ++ json(description.first_line()) ++ ` +
	`'}' ++ "\n"`

// StaleImmutable returns args for the stale-immutable detection log call.
// Revset captures immutable divergent commits — these are force-push leftovers.
func StaleImmutable() CommandArgs {
	return []string{
		"log",
		"-r", "divergent() & immutable()",
		"--no-graph",
		"--color", "never",
		"--ignore-working-copy",
		"-T", staleImmutableTemplate,
	}
}

// ParseStaleImmutable parses StaleImmutable() output into entries. Lines that
// don't decode, or carry no ids, are skipped.
func ParseStaleImmutable(output string) []StaleImmutableEntry {
	entries := []StaleImmutableEntry{}
	for e := range decodeLines[StaleImmutableEntry](output) {
		if e.ChangeId == "" || e.CommitId == "" {
			continue
		}
		e.LocalBookmarks = nonNil(e.LocalBookmarks)
		e.RemoteBookmarks = nonNil(e.RemoteBookmarks)
		entries = append(entries, e)
	}
	return entries
}

// StaleImmutableGroup is an actionable pair: one keeper (has bookmarks) and
// one stale copy (no bookmarks) sharing the same change_id.
type StaleImmutableGroup struct {
	ChangeId string              `json:"change_id"`
	Stale    StaleImmutableEntry `json:"stale"`
	Keeper   StaleImmutableEntry `json:"keeper"`
	// Safe = Stale.IsHead. `jj abandon` rebases descendants onto the abandoned
	// commit's PARENT — wrong destination if the stale copy carries work (it
	// should go onto Keeper instead). Only a leaf stale is safe to abandon
	// outright; the frontend's Clean up action filters on this and tells the
	// user to rebase the rest manually.
	Safe bool `json:"safe"`
}

// GroupStaleImmutable groups entries by change_id and identifies actionable
// pairs where exactly one copy has bookmarks (the keeper) and the other has
// none (the stale copy safe to abandon). Non-pairs and symmetric cases are
// excluded — they need manual resolution.
func GroupStaleImmutable(entries []StaleImmutableEntry) []StaleImmutableGroup {
	groups := []StaleImmutableGroup{}
	byChange := map[string][]StaleImmutableEntry{}
	var order []string
	for _, e := range entries {
		if _, exists := byChange[e.ChangeId]; !exists {
			order = append(order, e.ChangeId)
		}
		byChange[e.ChangeId] = append(byChange[e.ChangeId], e)
	}
	for _, cid := range order {
		copies := byChange[cid]
		if len(copies) != 2 {
			continue
		}
		bm0 := len(copies[0].LocalBookmarks) + len(copies[0].RemoteBookmarks)
		bm1 := len(copies[1].LocalBookmarks) + len(copies[1].RemoteBookmarks)
		if (bm0 == 0) == (bm1 == 0) {
			continue
		}
		keeper, stale := copies[0], copies[1]
		if bm0 == 0 {
			keeper, stale = copies[1], copies[0]
		}
		groups = append(groups, StaleImmutableGroup{
			ChangeId: cid, Keeper: keeper, Stale: stale, Safe: stale.IsHead,
		})
	}
	return groups
}
