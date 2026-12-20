package api

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tailscale/hujson"
)

func TestStandardizeJSONC_StripsCommentsAndTrailingCommas(t *testing.T) {
	input := []byte(`{
  // theme comment
  "theme": "gruvbox",
  "splitView": true, // trailing comma below
}`)
	out, err := standardizeJSONC(input)
	require.NoError(t, err)
	// Standardize replaces comments/commas with spaces — same byte offsets, no comments.
	assert.NotContains(t, string(out), "//")
	// Valid JSON now — json.Unmarshal must accept it.
	var m map[string]any
	require.NoError(t, unmarshalJSONC(out, &m))
	assert.Equal(t, "gruvbox", m["theme"])
	assert.Equal(t, true, m["splitView"])
}

func TestStandardizeJSONC_PlainJSONPassesThrough(t *testing.T) {
	input := []byte(`{"theme":"dark"}`)
	out, err := standardizeJSONC(input)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, unmarshalJSONC(out, &m))
	assert.Equal(t, "dark", m["theme"])
}

func TestStandardizeJSONC_InvalidReturnsError(t *testing.T) {
	_, err := standardizeJSONC([]byte(`{not json`))
	assert.Error(t, err)
}

func TestPatchPreservesComment(t *testing.T) {
	input := []byte(`{
  // keep this comment
  "theme": "dark",
  "splitView": false
}`)
	out, err := patchConfigKeys(input, map[string][]byte{
		"theme": []byte(`"light"`),
	})
	require.NoError(t, err)
	assert.Contains(t, string(out), "// keep this comment")
	assert.Contains(t, string(out), `"theme": "light"`)
}

// A key named twice: readers take the last occurrence, so the save must reach
// it — every occurrence gets the new value, comments intact.
func TestPatchDuplicateKey(t *testing.T) {
	input := []byte(`{
  "theme": "dark",
  // pasted from the docs
  "theme": "nord",
  "splitView": false
}`)
	out, err := patchConfigKeys(input, map[string][]byte{"theme": []byte(`"light"`)})
	require.NoError(t, err)
	assert.Equal(t, `{
  "theme": "light",
  // pasted from the docs
  "theme": "light",
  "splitView": false
}`, string(out))
	var m map[string]any
	require.NoError(t, unmarshalJSONC(out, &m))
	assert.Equal(t, "light", m["theme"])
}

// A save with no keys leaves a non-object root alone (the patch is empty, so
// nothing rejects the root) instead of panicking.
func TestPatchNoKeysNonObjectRoot(t *testing.T) {
	for _, root := range []string{`[]`, `"x"`, `null`, `[1, 2]`} {
		out, err := patchConfigKeys([]byte(root), map[string][]byte{})
		require.NoError(t, err, root)
		assert.Equal(t, root, string(out))
	}
}

// Patched values are stored compact, whatever their source's indentation — a
// pre-JSONC file's 4-space values must not spill into the template's layout.
func TestPatchCompactsValues(t *testing.T) {
	input := []byte("{\n  // c\n  \"rv\": {},\n  \"theme\": \"dark\"\n}")
	out, err := patchConfigKeys(input, map[string][]byte{
		"rv":    []byte("{\n    \"origin\": true,\n    \"upstream\": false\n}"),
		"theme": []byte(` "light" `),
	})
	require.NoError(t, err)
	assert.Equal(t, "{\n  // c\n  \"rv\": {\"origin\":true,\"upstream\":false},\n  \"theme\": \"light\"\n}", string(out))
}

func TestPatchAddsMissingKey(t *testing.T) {
	input := []byte(`{"theme":"dark"}`)
	out, err := patchConfigKeys(input, map[string][]byte{
		"splitView": []byte(`true`),
	})
	require.NoError(t, err)
	// Exact formatting is hujson's call; just verify it's present + parseable.
	var m map[string]any
	require.NoError(t, unmarshalJSONC(out, &m))
	assert.Equal(t, true, m["splitView"])
	assert.Equal(t, "dark", m["theme"])
}

func TestConfigTemplate_IsValidJSONC(t *testing.T) {
	_, err := hujson.Parse([]byte(configTemplate))
	require.NoError(t, err, "template must parse as JSONC")
}

func TestConfigTemplate_StandardizesToValidJSON(t *testing.T) {
	std, err := standardizeJSONC([]byte(configTemplate))
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(std, &m))
	// Must carry the default values the frontend's `defaults` object expects.
	// Keep this list in sync with frontend/src/lib/config.svelte.ts#defaults.
	assert.Equal(t, "dark", m["theme"])
	assert.Equal(t, false, m["splitView"])
	assert.Equal(t, float64(14), m["fontSize"])
	assert.Equal(t, "", m["fontUI"])
	assert.Equal(t, "", m["fontMono"])
	_, hasEditorArgs := m["editorArgs"]
	assert.True(t, hasEditorArgs, "editorArgs must be in template for the teaching comment")
}

func TestHasJSONCComments(t *testing.T) {
	tests := []struct {
		name string
		data string
		want bool
	}{
		{"empty", ``, false},
		{"plain object no comments", `{"theme":"dark"}`, false},
		{"line comment", `{"theme":"dark" // inline}`, true},
		{"block comment", `/* header */ {"theme":"dark"}`, true},
		{"// inside string", `{"url":"zed://ssh/host/file"}`, false},
		{"/* inside string", `{"tricky":"a/*b*/c"}`, false},
		{"escaped quote before //", `{"k":"value\"","other":1} // real comment`, true},
		// Escaped-backslash edge: \\ closes the escape state, so the following "
		// closes the string and the // outside is real. Gates a destructive
		// rewrite (MigrateConfigIfNeeded) so worth locking.
		{"escaped backslash before close", `{"k":"a\\"}// c`, true},
		{"windows path with // inside string", `{"p":"C:\\foo//bar"}`, false},
		{"slash not followed by slash or star", `{"x": 1/2}`, false}, // nonsense JSON but scan shouldn't false-positive
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, hasJSONCComments([]byte(tt.data)))
		})
	}
}

func TestConfigTemplate_ContainsTeachingComments(t *testing.T) {
	// Spot-check the comments the user will actually read. Don't over-specify
	// wording — just confirm the three "important" fields are commented.
	for _, key := range []string{"theme", "editorArgs", "fontSize"} {
		assert.Contains(t, configTemplate, `"`+key+`"`, "%s must be in template", key)
	}
	// Use the actual gate function — Contains("//") would pass on the GitHub
	// URL inside the template's string literal even if every comment were
	// removed; hasJSONCComments tracks string state.
	assert.True(t, hasJSONCComments([]byte(configTemplate)),
		"template must contain at least one out-of-string comment for migration idempotence")
}

func TestStandardizeJSONC_DoesNotMutateInput(t *testing.T) {
	// hujson.Standardize aliases the input buffer's Extra slices and writes
	// spaces over comment bytes in place. standardizeJSONC clones first so
	// callers can reuse the input — load-bearing for MigrateStateIfNeeded
	// which decodes config bytes via unmarshalJSONC then re-patches the SAME
	// buffer with removeConfigKeys.
	orig := []byte(`{"a":1, // comment
	"b":2}`)
	snap := string(orig)
	out, err := standardizeJSONC(orig)
	assert.NoError(t, err)
	assert.Equal(t, snap, string(orig), "input buffer must not be mutated")
	assert.NotContains(t, string(out), "//", "output should be plain JSON")
}
