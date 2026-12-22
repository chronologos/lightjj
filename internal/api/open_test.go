package api

import (
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"

	"github.com/chronologos/lightjj/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ptr(n int) *int { return &n }

// sh is a binary guaranteed present on PATH for the argv[0] LookPath check.
// Windows uses cmd instead.
func shellBin() string {
	if runtime.GOOS == "windows" {
		return "cmd"
	}
	return "sh"
}

func TestBuildEditorArgv(t *testing.T) {
	sh := shellBin()
	fileSub := func(f string, l *int) editorSubst { return editorSubst{File: f, Line: l} }
	tests := []struct {
		name    string
		tmpl    []string
		sub     editorSubst
		want    []string
		wantErr string
	}{
		{
			name: "placeholders substituted",
			tmpl: []string{sh, "--goto", "{file}:{line}"},
			sub:  fileSub("/a b/c.go", ptr(42)),
			want: []string{sh, "--goto", "/a b/c.go:42"},
		},
		{
			name: "no path placeholder appends {file}",
			tmpl: []string{sh},
			sub:  fileSub("/x.go", nil),
			want: []string{sh, "/x.go"},
		},
		{
			name: "nil line substitutes 1",
			tmpl: []string{sh, "-n", "+{line}", "{file}"},
			sub:  fileSub("/x.go", nil),
			want: []string{sh, "-n", "+1", "/x.go"},
		},
		{
			name: "{relpath} counts as path placeholder (no auto-append)",
			tmpl: []string{sh, "{relpath}"},
			sub:  editorSubst{File: "/repo/x.go", RelPath: "x.go"},
			want: []string{sh, "x.go"},
		},
		{
			name: "{urlpath} counts as path placeholder; {file} in a URL stays raw",
			tmpl: []string{sh, "zed://ssh/{host}{urlpath}", "scp://{host}/{file}"},
			sub:  editorSubst{File: "/r/a b.go", URLPath: "/r/a%20b.go", Host: "u@h"},
			want: []string{sh, "zed://ssh/u@h/r/a%20b.go", "scp://u@h//r/a b.go"},
		},
		{
			name: "{host}+{file} for SSH-URI editors",
			tmpl: []string{sh, "zed://ssh/{host}{file}"},
			sub:  editorSubst{File: "/home/u/repo/x.go", Host: "u@devbox"},
			want: []string{sh, "zed://ssh/u@devbox/home/u/repo/x.go"},
		},
		{
			name:    "empty template rejected",
			tmpl:    []string{},
			sub:     fileSub("/x.go", nil),
			wantErr: "no editor configured",
		},
		{
			name:    "relative argv0 rejected",
			tmpl:    []string{"./foo", "{file}"},
			sub:     fileSub("/x.go", nil),
			wantErr: "absolute path or bare command",
		},
		{
			name:    "parent-relative argv0 rejected",
			tmpl:    []string{"../foo", "{file}"},
			sub:     fileSub("/x.go", nil),
			wantErr: "absolute path or bare command",
		},
		{
			name:    "forward-slash relative argv0 rejected (Windows)",
			tmpl:    []string{"subdir/foo", "{file}"},
			sub:     fileSub("/x.go", nil),
			wantErr: "absolute path or bare command",
		},
		{
			name:    "placeholder in argv0 rejected",
			tmpl:    []string{"{file}"},
			sub:     fileSub("/repo/evil.sh", nil),
			wantErr: "cannot contain placeholders",
		},
		{
			name:    "{relpath} in argv0 rejected",
			tmpl:    []string{"{relpath}"},
			sub:     editorSubst{RelPath: "evil.sh"},
			wantErr: "cannot contain placeholders",
		},
		{
			name: "path containing {line} not double-substituted",
			tmpl: []string{sh, "{file}"},
			sub:  fileSub("/repo/src/{line}.go", ptr(42)),
			want: []string{sh, "/repo/src/{line}.go"},
		},
		{
			name: "path containing {host} not double-substituted",
			tmpl: []string{sh, "{file}"},
			sub:  editorSubst{File: "/repo/{host}/x.go", Host: "devbox"},
			want: []string{sh, "/repo/{host}/x.go"},
		},
		{
			name: "path containing {relpath} not double-substituted",
			tmpl: []string{sh, "{file}"},
			sub:  editorSubst{File: "/repo/{relpath}/x.go", RelPath: "EVIL"},
			want: []string{sh, "/repo/{relpath}/x.go"},
		},
		{
			name:    "missing binary on PATH rejected",
			tmpl:    []string{"lightjj-definitely-not-a-real-binary-xyz", "{file}"},
			sub:     fileSub("/x.go", nil),
			wantErr: "not found on PATH",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := buildEditorArgv(tt.tmpl, tt.sub)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestBuildEditorArgv_AbsoluteBinary(t *testing.T) {
	// Use a temp file as an "editor" to test absolute-path validation.
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-editor")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755))

	got, err := buildEditorArgv([]string{bin, "{file}"}, editorSubst{File: "/x.go"})
	require.NoError(t, err)
	assert.Equal(t, []string{bin, "/x.go"}, got)

	// Missing absolute binary rejected
	_, err = buildEditorArgv([]string{filepath.Join(dir, "missing"), "{file}"}, editorSubst{File: "/x.go"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
}

func TestEditorTemplate_ModeSelection(t *testing.T) {
	path := withConfigDir(t)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(`{
		"editorArgs": ["code", "--goto", "{file}:{line}"],
		"editorArgsRemote": ["zed", "zed://ssh/{host}{file}:{line}"]
	}`), 0o644))

	// Local mode: RepoDir set → editorArgs, {file} = filepath.Join
	{
		srv := NewServer(testutil.NewMockRunner(t), "/repo")
		tmpl, sub, err := srv.editorTemplate("src/x.go", ptr(7))
		require.NoError(t, err)
		assert.Equal(t, []string{"code", "--goto", "{file}:{line}"}, tmpl)
		assert.Equal(t, filepath.Join("/repo", "src/x.go"), sub.File)
		assert.Equal(t, "src/x.go", sub.RelPath)
		assert.Empty(t, sub.Host)
	}

	// --remote mode: RepoDir="" → editorArgsRemote, {file} = POSIX join of RepoPath
	{
		srv := NewServer(testutil.NewMockRunner(t), "")
		srv.RepoPath = "/home/u/repo"
		srv.SSHHost = "u@devbox"
		// Input uses filepath separator (what validateRepoRelativePath returns);
		// output must be POSIX regardless of host OS.
		tmpl, sub, err := srv.editorTemplate(filepath.Join("src", "x.go"), nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"zed", "zed://ssh/{host}{file}:{line}"}, tmpl)
		assert.Equal(t, "/home/u/repo/src/x.go", sub.File) // POSIX, not filepath
		assert.Equal(t, "src/x.go", sub.RelPath)           // POSIX (ToSlash)
		assert.Equal(t, "u@devbox", sub.Host)
	}
}

func TestHandleOpenFile_PathValidation(t *testing.T) {
	withConfigDir(t) // a path these rows let through must not reach a real editor config
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, t.TempDir())

	cases := []struct{ body, wantErr string }{
		{`{"path":""}`, "path is required"},
		{`{"path":"/etc/passwd"}`, "absolute"},
		{`{"path":"../escape"}`, "traversal"},
		{`{"path":".jj/repo/op_heads/heads/x"}`, "internal"},
	}
	if runtime.GOOS == "windows" {
		// Windows would open another name than the one asked for.
		cases = append(cases, []struct{ body, wantErr string }{
			{`{"path":".. "}`, "trailing space or period"},
			{`{"path":"..."}`, "trailing space or period"},
			{`{"path":"src/a.go."}`, "trailing space or period"},
			{`{"path":"src /a.go"}`, "trailing space or period"},
			// Not a working-copy file there: the local writer refuses the same.
			{`{"path":"src/a.go:x"}`, "colon"},
			{`{"path":"aa:b/c"}`, "colon"},
			{`{"path":"nul"}`, "device name"},
			{`{"path":"src/con"}`, "device name"},
		}...)
	}
	for _, c := range cases {
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/open-file", []byte(c.body)))
		assert.Equal(t, 400, w.Code, c.body)
		assert.Contains(t, w.Body.String(), c.wantErr, c.body)
	}
}

func TestHandleOpenFile_NoEditorConfigured(t *testing.T) {
	withConfigDir(t) // empty config dir → no editorArgs
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, t.TempDir())

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/open-file", []byte(`{"path":"a.go"}`)))
	assert.Equal(t, 400, w.Code)
	assert.Contains(t, w.Body.String(), "no editor configured")
}

func TestHandleOpenFile_RemoteModeNoConfig(t *testing.T) {
	// --remote mode with no editorArgsRemote → "no editor configured"
	// (not a 501 — the feature is usable if configured).
	withConfigDir(t)
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, "")

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/open-file", []byte(`{"path":"a.go"}`)))
	assert.Equal(t, 400, w.Code)
	assert.Contains(t, w.Body.String(), "no editor configured")
}

func TestReadConfigEditor(t *testing.T) {
	path := withConfigDir(t)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(`{"editorArgs":["code","--goto","{file}:{line}"],"editorArgsRemote":["zed","{host}{file}"],"theme":"dark"}`), 0o644))

	got, err := readConfigEditor()
	require.NoError(t, err)
	assert.Equal(t, []string{"code", "--goto", "{file}:{line}"}, got.EditorArgs)
	assert.Equal(t, []string{"zed", "{host}{file}"}, got.EditorArgsRemote)
}

func TestReadConfigEditor_AcceptsJSONCWithComments(t *testing.T) {
	path := withConfigDir(t)
	seedConfig(t, path, `{
  // teaching comment
  "editorArgs": ["zed", "{file}:{line}"],
  "theme": "dark", // trailing comma
}`)
	cfg, err := readConfigEditor()
	require.NoError(t, err)
	assert.Equal(t, []string{"zed", "{file}:{line}"}, cfg.EditorArgs)
}

func TestValidateRepoRelativePath(t *testing.T) {
	cases := []struct{ in, wantErr string }{
		{"", "path is required"},
		{"a\x00b", "invalid path"},
		{"/abs", "absolute"},
		{"../x", "traversal"},
		{"..", "traversal"},
		{"a/../../x", "traversal"},
		{"a/b/../../../x", "traversal"},
		{".jj", "internal"},
		{".jj/x", "internal"},
		{".git/x", "internal"},
		{".GIT/hooks/pre-commit", "internal"},
		{".Jj", "internal"},
	}
	if runtime.GOOS == "windows" {
		// filepath.IsAbs is false for all but the last two.
		cases = append(cases, []struct{ in, wantErr string }{
			{`..\x`, "traversal"}, {`a\..\..\x`, "traversal"},
			{`\abs`, "absolute"}, {`\..\x`, "absolute"}, {"C:x", "absolute"},
			{`C:\x`, "absolute"}, {`\\srv\share\x`, "absolute"},
		}...)
	}
	for _, c := range cases {
		_, err := validateRepoRelativePath(c.in)
		require.Error(t, err, c.in)
		assert.Contains(t, err.Error(), c.wantErr, c.in)
	}

	// Happy path
	cleaned, err := validateRepoRelativePath("src/main.go")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join("src", "main.go"), cleaned)
	// A name that only begins with dots stays in the repository.
	for _, ok := range []string{".gitignore", ".jjconfig", "src/.git", "a/.jj/x", "..data/x", "..data", "..x", "...", ".../x", "a/../..b"} {
		_, err := validateRepoRelativePath(ok)
		assert.NoError(t, err, ok)
	}
}

// The Zed template docs/CONFIG.md gives for --remote mode, on names holding what
// a URL gives a meaning: a URL parser must read the whole path back, and only
// {urlpath} is encoded.
func TestDocumentedRemoteEditorURL(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "CONFIG.md"))
	require.NoError(t, err)
	m := regexp.MustCompile(`(?m)^\{ "editorArgsRemote": .*\}$`).FindSubmatch(doc)
	require.NotNil(t, m, "docs/CONFIG.md's editorArgsRemote example")
	cfgPath := withConfigDir(t)
	require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o755))
	require.NoError(t, os.WriteFile(cfgPath, m[0], 0o644))

	srv := NewServer(testutil.NewMockRunner(t), "")
	srv.RepoPath = `/home/u/my "odd" repo's dir`
	srv.SSHHost = "u@devbox"
	names := []string{
		"a b.md", "notes #1.md", "what?.md", "100%.md", "a%20b.md", "ü日.md", "a+b&c=d;e,f.md", "[x].md", "src/x.go",
	}
	if runtime.GOOS != "windows" { // where it separates directories
		names = append(names, `back\slash.md`)
	}
	for _, name := range names {
		tmpl, sub, err := srv.editorTemplate(filepath.FromSlash(name), nil)
		require.NoError(t, err)
		require.Equal(t, "zed", tmpl[0])
		argv, err := buildEditorArgv(append([]string{shellBin()}, tmpl[1:]...), sub) // zed needn't be installed
		require.NoError(t, err)
		require.Len(t, argv, 2, name)
		assert.NotContains(t, argv[1], " ", name)
		u, err := url.Parse(argv[1])
		require.NoError(t, err, argv[1])
		assert.Equal(t, "zed", u.Scheme)
		assert.Equal(t, "ssh", u.Host)
		assert.Equal(t, "/u@devbox"+srv.RepoPath+"/"+name, u.Path, argv[1])
		assert.Empty(t, u.RawQuery, argv[1])
		assert.Empty(t, u.Fragment, argv[1])
	}
}

func TestEditorTemplate_LocalURLPath(t *testing.T) {
	path := withConfigDir(t)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(`{"editorArgs": ["x", "vscode://file{urlpath}:{line}"]}`), 0o644))
	srv := NewServer(testutil.NewMockRunner(t), filepath.FromSlash("/re po"))
	_, sub, err := srv.editorTemplate(filepath.Join("src", "a #1.go"), nil)
	require.NoError(t, err)
	assert.Equal(t, "/re%20po/src/a%20%231.go", sub.URLPath)
	assert.Equal(t, filepath.FromSlash("/re po/src/a #1.go"), sub.File, "{file} stays as it is")
	assert.Equal(t, "/C:/re%20po/a.go", urlPath("C:/re po/a.go"))
}
