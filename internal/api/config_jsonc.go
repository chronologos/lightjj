package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/tailscale/hujson"
)

// hasJSONCComments reports whether data contains any // or /* sequence
// outside of a JSON string literal. Used to detect pre-1.20 plain-JSON
// configs that haven't yet been reseeded with the teaching-comment template.
// Pure byte scan — doesn't require parsing, ~20 ns on a 10KB config.
// NOT a full JSON lexer: it only tracks string state (escape-aware) which is
// sufficient to distinguish comment markers from in-string slashes.
func hasJSONCComments(data []byte) bool {
	inString := false
	escape := false
	for i := 0; i < len(data); i++ {
		c := data[i]
		if inString {
			if escape {
				escape = false
				continue
			}
			switch c {
			case '\\':
				escape = true
			case '"':
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			continue
		}
		if c == '/' && i+1 < len(data) && (data[i+1] == '/' || data[i+1] == '*') {
			return true
		}
	}
	return false
}

// standardizeJSONC converts JSONC (with comments / trailing commas) into plain
// JSON bytes of identical length — comments and trailing commas are replaced
// with spaces, preserving byte offsets so error messages still point at the
// right column. Pure passthrough for plain JSON.
//
// hujson.Standardize MUTATES its input (Parse aliases the buffer's Extra
// slices; Standardize then writes spaces into them). We clone first so callers
// can safely reuse `data` afterwards — MigrateStateIfNeeded decodes config
// bytes via unmarshalJSONC then re-patches the SAME buffer with
// removeConfigKeys; without the clone the migration would strip every comment
// from config.json. ~10KB allocation, negligible.
func standardizeJSONC(data []byte) ([]byte, error) {
	return hujson.Standardize(bytes.Clone(data))
}

// unmarshalJSONC is the "Standardize → json.Unmarshal" idiom one call. Callers
// that want typed decoding of a JSONC file should use this.
func unmarshalJSONC(data []byte, v any) error {
	std, err := standardizeJSONC(data)
	if err != nil {
		return err
	}
	return json.Unmarshal(std, v)
}

// patchConfigKeys applies an "add" RFC 6902 patch for each (key, rawJSONValue)
// pair, returning the Pack()'d bytes. "add" replaces on existing keys and
// inserts on missing — same behaviour as maps.Copy over a RawMessage map.
//
// Comments attached to EXISTING members survive (ObjectMember.Name carries the
// BeforeExtra; replace only swaps the Value). NEW members get no comments —
// hujson has no public API for attaching Extra to an inserted node.
//
// The patch document itself is built from RawMessage values, which the caller
// has already verified as valid JSON (or which came from json.Marshal).
//
// A hand-edited file can name a key twice (a snippet pasted below the
// template's own line). The patch replaces only the first, but every reader —
// the browser's JSON.parse, encoding/json — takes the last, so the save would
// silently not stick. Every member with a patched name gets the new value.
func patchConfigKeys(existing []byte, keys map[string][]byte) ([]byte, error) {
	v, err := hujson.Parse(existing)
	if err != nil {
		return nil, fmt.Errorf("parse existing config: %w", err)
	}
	patch, err := buildAddPatch(keys)
	if err != nil {
		return nil, err
	}
	if err := v.Patch(patch); err != nil {
		return nil, fmt.Errorf("patch config: %w", err)
	}
	obj, ok := v.Value.(*hujson.Object)
	if !ok { // only reachable with no keys: any add on a non-object root fails above
		return v.Pack(), nil
	}
	for i := range obj.Members {
		name, _ := obj.Members[i].Name.Value.(hujson.Literal)
		raw, ok := keys[name.String()]
		if !ok {
			continue
		}
		// Compact, as json.Marshal of the patch document does: a value must not
		// carry its source's indentation (an old file's, via MigrateConfigIfNeeded)
		// into the user's layout.
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			return nil, fmt.Errorf("patch config: %w", err)
		}
		nv, err := hujson.Parse(compact.Bytes())
		if err != nil {
			return nil, fmt.Errorf("patch config: %w", err)
		}
		obj.Members[i].Value.Value = nv.Value
	}
	return v.Pack(), nil
}

// mergeChoices replaces, in keys, a save's changes to the two config values that
// hold many separate choices with the whole value to write: what the file has,
// with those changes made. Instances sharing one config.json each know only the
// choices the file had when their page loaded, so a save of the whole value
// erased whatever the others had chosen since.
//
//	remoteVisibility:     {repo: {remote: entry}} — an entry replaces the file's
//	                      entry whole (its lists belong to its `visible`), null
//	                      removes it
//	hiddenCommentAuthors: {author: true} hides, {author: null} shows again; the
//	                      file has a list
//
// A list of authors is the whole value, as pages loaded from an older lightjj
// send it. The frontend's half is config-slots.ts.
func mergeChoices(existing []byte, keys map[string][]byte) error {
	vis, hasVis := keys["remoteVisibility"]
	authors, hasAuthors := keys["hiddenCommentAuthors"]
	if !hasVis && !hasAuthors {
		return nil
	}
	var file map[string]json.RawMessage
	if err := unmarshalJSONC(existing, &file); err != nil {
		return fmt.Errorf("parse existing config: %w", err)
	}
	if hasVis {
		merged, err := mergeMembers(file["remoteVisibility"], vis, 2)
		if err != nil {
			return err
		}
		keys["remoteVisibility"] = merged
	}
	var changed map[string]*bool
	if hasAuthors && json.Unmarshal(authors, &changed) == nil && changed != nil {
		merged, err := mergeSet(file["hiddenCommentAuthors"], changed)
		if err != nil {
			return err
		}
		keys["hiddenCommentAuthors"] = merged
	}
	return nil
}

// mergeMembers applies the members of change to the object old, down to depth
// levels: a null member is removed, any other replaces old's. An old value that
// isn't an object has no members to keep.
func mergeMembers(old, change json.RawMessage, depth int) (json.RawMessage, error) {
	var members map[string]json.RawMessage
	if depth == 0 || json.Unmarshal(change, &members) != nil || members == nil {
		return change, nil
	}
	var out map[string]json.RawMessage
	if json.Unmarshal(old, &out) != nil || out == nil {
		out = map[string]json.RawMessage{}
	}
	for name, v := range members {
		if string(v) == "null" {
			delete(out, name)
			continue
		}
		merged, err := mergeMembers(out[name], v, depth-1)
		if err != nil {
			return nil, err
		}
		out[name] = merged
	}
	return marshalPlain(out)
}

// mergeSet adds to the list old the names that changed maps to true and drops
// the others it names. The rest of the list keeps its order.
func mergeSet(old json.RawMessage, changed map[string]*bool) (json.RawMessage, error) {
	var list []any
	_ = json.Unmarshal(old, &list) // absent or not a list: nothing to keep
	out := make([]any, 0, len(list)+len(changed))
	for _, e := range list {
		if name, ok := e.(string); ok {
			if _, named := changed[name]; named {
				continue
			}
		}
		out = append(out, e)
	}
	for _, name := range slices.Sorted(maps.Keys(changed)) {
		if in := changed[name]; in != nil && *in {
			out = append(out, name)
		}
	}
	return marshalPlain(out)
}

// marshalPlain is json.Marshal without its HTML escaping: a repo path with "&"
// stays readable in a file people edit.
func marshalPlain(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(buf.Bytes()), nil
}

// removeConfigKeys applies an RFC 6902 "remove" patch for each key, returning
// the Pack()'d bytes. Comments on the REMAINING members survive (same AST
// preservation as patchConfigKeys). Only pass keys that exist in `existing` —
// per RFC 6902, removing an absent path is an error, and hujson surfaces it.
// Used by the one-shot state migration (state.go) to strip legacy
// openTabs/recentActions keys out of config.json.
func removeConfigKeys(existing []byte, keys []string) ([]byte, error) {
	v, err := hujson.Parse(existing)
	if err != nil {
		return nil, fmt.Errorf("parse existing config: %w", err)
	}
	type op struct {
		Op   string `json:"op"`
		Path string `json:"path"`
	}
	ops := make([]op, 0, len(keys))
	for _, k := range keys {
		ops = append(ops, op{Op: "remove", Path: "/" + escapePointer(k)})
	}
	patch, err := json.Marshal(ops)
	if err != nil {
		return nil, err
	}
	if err := v.Patch(patch); err != nil {
		return nil, fmt.Errorf("patch config: %w", err)
	}
	return v.Pack(), nil
}

// buildAddPatch composes a JSON Patch document. Keys go through json.Marshal
// for JSON-Pointer escaping (/ → ~1, ~ → ~0) — a config key containing "/"
// isn't a supported shape today, but doing it right costs nothing.
func buildAddPatch(keys map[string][]byte) ([]byte, error) {
	type op struct {
		Op    string          `json:"op"`
		Path  string          `json:"path"`
		Value json.RawMessage `json:"value"`
	}
	ops := make([]op, 0, len(keys))
	for k, v := range keys {
		ops = append(ops, op{Op: "add", Path: "/" + escapePointer(k), Value: v})
	}
	return json.Marshal(ops)
}

// escapePointer applies RFC 6901 escaping: ~ → ~0, / → ~1.
func escapePointer(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '~':
			out = append(out, '~', '0')
		case '/':
			out = append(out, '~', '1')
		default:
			out = append(out, s[i])
		}
	}
	return string(out)
}
