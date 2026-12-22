package jj

import (
	"encoding/json"
	"strings"
)

// Alias represents a user-defined jj alias from the [aliases] config section.
type Alias struct {
	Name    string   `json:"name"`
	Command []string `json:"command"`       // e.g. ["git", "fetch", "-b", "glob:alice/*"]
	Doc     string   `json:"doc,omitempty"` // optional description from table-form aliases
}

// RevsetAlias is one [revset-aliases] entry, jj's built-in ones included.
type RevsetAlias struct {
	Name       string `json:"name"` // the declaration: "HEAD", "user(x)", "grep:x"
	Definition string `json:"definition"`
	Doc        string `json:"doc,omitempty"`
}

const configEntryTemplate = `'{"key":' ++ json(name) ++ ',"value":' ++ json(value) ++ '}' ++ "\n"`

// ConfigListAliases emits one {"key","value"} object per config entry. jj decodes
// the TOML; we never see its quoting.
func ConfigListAliases() CommandArgs {
	return []string{"config", "list", "aliases", "--color", "never", "--ignore-working-copy",
		"-T", configEntryTemplate}
}

// ConfigRevsetAliases is ConfigListAliases for [revset-aliases], with jj's
// own definitions (trunk(), mutable(), …) where the user has none.
func ConfigRevsetAliases() CommandArgs {
	return []string{"config", "list", "revset-aliases", "--include-defaults", "--color", "never", "--ignore-working-copy",
		"-T", configEntryTemplate}
}

// NoEditor is what RunAlias has jj run in place of an editor. No program has
// this name, so a command that needs one fails at once, and jj's error quotes
// it: it reads as the reason. A program that prints a message and fails would
// have to exist on every platform and, in SSH mode, on the remote.
const NoEditor = "lightjj cannot open an editor: run this in a terminal"

// AliasRunKey is a config key jj knows nothing of. RunAlias sets it to the
// run's id, so the run's process can be found by its command line, on whichever
// machine jj runs (stopAliasScript, internal/api/alias_run.go).
const AliasRunKey = "lightjj.alias-run"

// RunAlias runs a user's alias with nobody at a terminal: no colour codes, and
// no editor (NoEditor stands in for the text, diff and merge editors: a terminal
// one would wait for keys nobody can type, a GUI one would open on the machine
// jj runs on). An alias that names its own, with --config or --tool, still gets
// it, and so does a jj that an alias's script starts. runID: see AliasRunKey.
func RunAlias(name, runID string) CommandArgs {
	none := `=["` + NoEditor + `"]`
	return []string{"--color=never",
		"--config=ui.editor" + none, "--config=ui.diff-editor" + none, "--config=ui.merge-editor" + none,
		"--config=" + AliasRunKey + "=" + runID, name}
}

// ParseAliases parses ConfigListAliases output. An alias is either a list
// (`aliases.l = [...]`) or a table, which arrives as one entry per sub-field
// (`aliases.s.definition`, `aliases.s.doc`). Entries that never yield a runnable
// command are dropped; so are lines that aren't ours (jj warnings), and names
// jj can't run as an alias: one that begins with a dash is an option to it
// (`--config=…` ran the default command), and an empty one is nothing.
func ParseAliases(output string) []Alias {
	aliases := []Alias{}
	for _, e := range parseAliasTable(output, "aliases.") {
		if e.name == "" || strings.HasPrefix(e.name, "-") {
			continue
		}
		a := Alias{Name: e.name, Doc: e.doc}
		// A value of the wrong type leaves the field empty: jj rejects it too.
		if json.Unmarshal(e.definition, &a.Command) == nil && len(a.Command) > 0 {
			aliases = append(aliases, a)
		}
	}
	return aliases
}

// ParseRevsetAliases parses ConfigRevsetAliases output (string definitions;
// otherwise as ParseAliases).
func ParseRevsetAliases(output string) []RevsetAlias {
	aliases := []RevsetAlias{}
	for _, e := range parseAliasTable(output, "revset-aliases.") {
		a := RevsetAlias{Name: e.name, Doc: e.doc}
		if json.Unmarshal(e.definition, &a.Definition) == nil && a.Definition != "" {
			a.Definition = strings.TrimSpace(a.Definition)
			aliases = append(aliases, a)
		}
	}
	return aliases
}

type aliasEntry struct {
	name, doc  string
	definition json.RawMessage
}

// parseAliasTable coalesces a config table's entries by alias name, in
// first-seen order.
func parseAliasTable(output, prefix string) []*aliasEntry {
	entries := []*aliasEntry{}
	byName := map[string]*aliasEntry{}
	type configRecord struct {
		Key   string          `json:"key"`
		Value json.RawMessage `json:"value"`
	}
	for rec := range decodeLines[configRecord](output) {
		name, field, ok := splitAliasKey(rec.Key, prefix)
		if !ok {
			continue
		}
		e := byName[name]
		if e == nil {
			e = &aliasEntry{name: name}
			byName[name] = e
			entries = append(entries, e)
		}
		switch field {
		case "", "definition":
			e.definition = rec.Value
		case "doc":
			_ = json.Unmarshal(rec.Value, &e.doc)
		}
	}
	return entries
}

// splitAliasKey splits `<prefix><name>[.<field>]`. jj quotes a name TOML can't
// write bare (`aliases."a.b"`), so a dot inside quotes is part of the name.
func splitAliasKey(key, prefix string) (name, field string, ok bool) {
	rest, ok := strings.CutPrefix(key, prefix)
	if !ok || rest == "" {
		return "", "", false
	}
	switch rest[0] {
	case '"':
		dec := json.NewDecoder(strings.NewReader(rest)) // TOML basic string ≈ JSON string
		if dec.Decode(&name) != nil {
			return "", "", false
		}
		rest = rest[dec.InputOffset():]
	case '\'':
		name, rest, ok = strings.Cut(rest[1:], "'")
		if !ok {
			return "", "", false
		}
	default:
		name, field, _ = strings.Cut(rest, ".")
		return name, field, true
	}
	return name, strings.TrimPrefix(rest, "."), true
}
