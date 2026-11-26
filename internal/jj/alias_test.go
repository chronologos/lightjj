package jj

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Recorded from jj 0.40 / 0.43 / 0.47 (identical), plus the warnings they add.
func TestParseAliases(t *testing.T) {
	got := ParseAliases("Warning: Failed to load `aliases.bad`: Expected a string list\n" +
		`{"key":"aliases.l","value":["log","-r","@"]}
{"key":"aliases.\"my alias\"","value":["show"]}
{"key":"aliases.\"a.b\"","value":["status"]}
{"key":"aliases.'q\"q'","value":["status"]}
{"key":"aliases.definition","value":["status"]}
{"key":"aliases.doc","value":["status"]}
{"key":"aliases.multi","value":["util","exec","--","bash","-c","set -e\necho \"hi \\n there\"\n",""]}
{"key":"aliases.s.doc","value":"a = b \"q\""}
{"key":"aliases.s.definition","value":["show"]}
{"key":"aliases.\"x.doc\"","value":["log"]}
{"key":"aliases.\"x y\".definition","value":["log"]}
{"key":"aliases.bad","value":"notalist"}
{"key":"aliases.empty","value":[]}
{"key":"aliases.orphan.doc","value":"no definition"}
{"key":"aliases.\"日本\"","value":["log"]}
`)
	assert.Equal(t, []Alias{
		{Name: "l", Command: []string{"log", "-r", "@"}},
		{Name: "my alias", Command: []string{"show"}},
		{Name: "a.b", Command: []string{"status"}},
		{Name: `q"q`, Command: []string{"status"}},
		{Name: "definition", Command: []string{"status"}},
		{Name: "doc", Command: []string{"status"}},
		{Name: "multi", Command: []string{"util", "exec", "--", "bash", "-c", "set -e\necho \"hi \\n there\"\n", ""}},
		{Name: "s", Command: []string{"show"}, Doc: `a = b "q"`},
		{Name: "x.doc", Command: []string{"log"}},
		{Name: "x y", Command: []string{"log"}},
		{Name: "日本", Command: []string{"log"}},
	}, got)
}

func TestParseAliases_None(t *testing.T) {
	assert.Equal(t, []Alias{}, ParseAliases(""))
	assert.Equal(t, []Alias{}, ParseAliases("Warning: No matching config key for aliases\n"))
	assert.Equal(t, []Alias{}, ParseAliases(`{"key":"aliases.","value":["x"]}`+"\n"+`{"key":"aliases.\"x","value":["x"]}`+"\n"+`{"key":"ui.color","value":["x"]}`))
}

// Recorded from jj 0.47.
func TestParseRevsetAliases(t *testing.T) {
	assert.Equal(t, []RevsetAlias{
		{Name: "trunk()", Definition: "main@origin"},
		{Name: "builtin_immutable_heads()", Definition: "trunk() | tags()"},
		{Name: "user(x)", Definition: "author(x) | committer(x)"},
		{Name: "HEAD", Definition: "@-", Doc: "parent"},
		{Name: "grep:x", Definition: "description(regex:x)"},
	}, ParseRevsetAliases(`{"key":"revset-aliases.\"trunk()\"","value":"main@origin"}
{"key":"revset-aliases.\"builtin_immutable_heads()\"","value":"trunk() | tags()\n"}
{"key":"revset-aliases.\"user(x)\"","value":"author(x) | committer(x)"}
{"key":"revset-aliases.HEAD.definition","value":"@-"}
{"key":"revset-aliases.HEAD.doc","value":"parent"}
{"key":"revset-aliases.'grep:x'","value":"description(regex:x)"}
{"key":"revset-aliases.bad","value":["not","a","string"]}
{"key":"aliases.l","value":"log"}
Warning: something
`))
	assert.Equal(t, []RevsetAlias{}, ParseRevsetAliases(""))
}

func TestParseTagNames(t *testing.T) {
	assert.Equal(t, []string{"v1.0", "a\"b"}, ParseTagNames("\"v1.0\"\nWarning: x\n\"a\\\"b\"\n"))
	assert.Equal(t, []string{}, ParseTagNames(""))
}
