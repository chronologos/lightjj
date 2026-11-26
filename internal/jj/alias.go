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

// ParseAliases parses ConfigListAliases output. An alias is either a list
// (`aliases.l = [...]`) or a table, which arrives as one entry per sub-field
// (`aliases.s.definition`, `aliases.s.doc`). Entries that never yield a runnable
// command are dropped; so are lines that aren't ours (jj warnings).
func ParseAliases(output string) []Alias {
	aliases := []Alias{}
	for _, e := range parseAliasTable(output, "aliases.") {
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
	for line := range strings.SplitSeq(output, "\n") {
		var rec struct {
			Key   string          `json:"key"`
			Value json.RawMessage `json:"value"`
		}
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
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
