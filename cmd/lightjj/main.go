package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/chronologos/lightjj/internal/api"
	"github.com/chronologos/lightjj/internal/jj"
	"github.com/chronologos/lightjj/internal/runner"
)

// version is set at build time via -ldflags "-X main.version=$(cat version.txt)".
// If unset (e.g. `go install ...@latest`), resolvedVersion() falls back to the
// module version embedded by the Go toolchain.
var version string

func resolvedVersion() string {
	if version != "" {
		return strings.TrimSpace(version)
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return strings.TrimPrefix(info.Main.Version, "v")
	}
	return "dev"
}

func main() {
	// Subcommand dispatch — `lightjj api` / `lightjj sessions` / `lightjj
	// skill` — before flag.Parse() so each owns its own FlagSet (`api --addr`
	// ≠ server `--addr`). The existing `--apply-hunks` stays as a flag (jj
	// invokes us with flags, not verbs — different caller, different
	// contract). Verb match is case-sensitive; the flag.NArg() guard below
	// catches typo'd verbs that would otherwise silently launch the server.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "api":
			os.Exit(runAPISubcommand(os.Args[2:]))
		case "sessions":
			os.Exit(runSessionsSubcommand(os.Args[2:]))
		case "skill":
			os.Exit(runSkillSubcommand(os.Args[2:]))
		}
	}

	repoDir := flag.String("R", "", "Path to jj repository (default: current directory)")
	remote := flag.String("remote", "", "Remote repo as user@host:/path (SSH proxy mode)")
	addr := flag.String("addr", "localhost:0", "Listen address (default: random port on localhost)")
	noBrowser := flag.Bool("no-browser", false, "Don't open browser automatically")
	showVersion := flag.Bool("version", false, "Print version and exit")
	snapshotInterval := flag.Duration("snapshot-interval", 5*time.Second, "Auto-refresh poll interval — jj util snapshot locally, jj op log over SSH (0 disables the loop)")
	noWatch := flag.Bool("no-watch", false, "Disable filesystem watch + SSE auto-refresh")
	defaultRemote := flag.String("default-remote", "", "Remote name to prefer (overrides jj config git.push; defaults to origin)")
	autoShutdown := flag.Duration("auto-shutdown", 0, "Shut down after this `duration` with no browser tabs connected (0 to disable)")
	applyHunks := flag.String("apply-hunks", "", "Internal: diff-editor re-entry. Args: <spec.json> $left $right")
	copyFile := flag.String("copy-file", "", "Internal: merge-tool re-entry. Args: <src> $output")
	var allowedHosts hostList
	flag.Var(&allowedHosts, "allowed-host", "Extra `hostname` to accept in Host/Origin, e.g. when behind a reverse proxy (repeatable or comma-separated; exact match, no wildcards). lightjj has no auth — anyone who can reach it via this host can run jj commands")
	flag.Usage = func() {
		fmt.Fprint(os.Stderr, `usage: lightjj [flags]                  open the UI for the current repo
       lightjj api METHOD PATH [BODY]  call a running lightjj's HTTP API
       lightjj sessions [--json]       list running instances
       lightjj skill [install]         print or install the agent skill

flags:
`)
		flag.PrintDefaults()
	}
	flag.Parse()

	if *showVersion {
		fmt.Printf("lightjj v%s\n", resolvedVersion())
		return
	}

	// Diff-editor re-entry. jj invokes us as:
	//   lightjj --apply-hunks=<spec> $left $right
	// Server flags are at their defaults — unused. flag.Args() holds the
	// two positional dirs jj passes. Errors go to stderr (jj captures and
	// surfaces them); nonzero exit aborts the split so jj rolls back.
	if *applyHunks != "" {
		args := flag.Args()
		if len(args) != 2 {
			fmt.Fprintf(os.Stderr, "apply-hunks: expected $left $right, got %d args\n", len(args))
			os.Exit(1)
		}
		if err := applyHunkSpec(*applyHunks, args[0], args[1]); err != nil {
			fmt.Fprintf(os.Stderr, "apply-hunks: %v\n", err)
			os.Exit(1)
		}
		return
	}

	// Merge-tool re-entry (jj.ResolveApply): lightjj --copy-file=<src> $output
	if *copyFile != "" {
		if flag.NArg() != 1 {
			fmt.Fprintf(os.Stderr, "copy-file: expected $output, got %d args\n", flag.NArg())
			os.Exit(1)
		}
		if err := copyOver(*copyFile, flag.Arg(0)); err != nil {
			fmt.Fprintf(os.Stderr, "copy-file: %v\n", err)
			os.Exit(1)
		}
		return
	}

	// Stray positional args: today the server ignores them, so a typo'd verb
	// (`lightjj API`) silently launches the server. Error instead.
	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "lightjj: unexpected argument %q (did you mean a subcommand? try `lightjj api`, `lightjj sessions` or `lightjj skill`)\n", flag.Arg(0))
		os.Exit(2)
	}

	// Validated before any jj/SSH work so a typo fails fast. Empty list →
	// loopback-only, identical to the pre-#45 localhostOnly middleware.
	hostPolicy, err := api.NewHostPolicy(allowedHosts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "lightjj: %v\n", err)
		os.Exit(2)
	}

	var cmdRunner runner.CommandRunner
	var sshRunner *runner.SSHRunner // non-nil only in --remote mode; used for the SSH watcher
	var resolvedRepoDir string      // absolute path for local mode, empty for SSH
	var displayHost, displayPath, sshHost string

	if *remote != "" {
		host, rawPath, err := parseRemoteSpec(*remote)
		if err != nil {
			log.Fatalf("invalid remote: %v", err)
		}
		sshHost = host // full user@host spec → Server.SSHHost → {host} placeholder
		sshRunner = runner.NewSSHRunner(host, rawPath)
		canonical, err := remoteRoot(sshRunner, rawPath)
		if err != nil {
			log.Fatalf("%v", err)
		}
		// Same runner, so its login-shell check isn't repeated; nothing
		// else uses it yet.
		sshRunner.RepoPath = canonical
		cmdRunner = sshRunner
		// Strip user@ prefix for display
		displayHost = host
		if at := strings.LastIndex(host, "@"); at != -1 {
			displayHost = host[at+1:]
		}
		displayPath = canonical
	} else {
		dir := *repoDir
		if dir == "" {
			var err error
			dir, err = os.Getwd()
			if err != nil {
				log.Fatalf("failed to get working directory: %v", err)
			}
		}
		lr := runner.NewLocalRunner(dir)
		resolvedRepoDir = lr.RepoDir
		cmdRunner = lr
		displayHost, _ = os.Hostname()
		displayPath = resolvedRepoDir
	}

	// makeServer sets all per-repo Server fields. BOTH the startup tab and
	// the dynamic-tab factory call this — adding a new Server field here
	// (and only here) keeps the two paths in sync. isSSH selects watcher
	// mode: local fsnotify vs SSH op-id polling.
	// Resolved once — all tabs share the same binary. Empty in SSH mode
	// (where diff-editor re-entry is unavailable anyway) and on the rare
	// Executable() failure (handleSplitHunks checks and returns 501).
	var selfBinary string
	if sshRunner == nil {
		if exe, err := os.Executable(); err == nil {
			selfBinary = exe
		}
	}

	makeServer := func(r runner.CommandRunner, repoDir, repoPath string, isSSH bool) *api.Server {
		s := api.NewServer(r, repoDir) // DefaultRemote = "origin"
		s.SelfBinary = selfBinary
		// Priority: explicit --default-remote flag > jj config git.push > "origin".
		// jj config is per-repo, so tabs on different repos get different defaults.
		// One extra round trip at tab-open (~20ms local, ~440ms SSH — acceptable).
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if out, err := r.Run(ctx, jj.ConfigGet("git.push")); err == nil {
			if v := strings.TrimSpace(string(out)); v != "" {
				s.DefaultRemote = v
			}
		}
		// Second config read — same ctx budget (both are fast even over SSH;
		// config-get doesn't touch the working copy). Empty = jj's built-in
		// default; frontend shows generic placeholder. Non-empty = user's
		// custom revset; frontend shows it so "why is X missing" is visible.
		if out, err := r.Run(ctx, jj.ConfigGet("revsets.log")); err == nil {
			s.ConfiguredLogRevset = strings.TrimSpace(string(out))
		}
		cancel()
		if *defaultRemote != "" {
			s.DefaultRemote = *defaultRemote
		}
		s.Hostname = displayHost
		s.RepoPath = repoPath
		s.SSHHost = sshHost
		if !*noWatch {
			if isSSH {
				s.Watcher = api.NewSSHWatcher(s, *snapshotInterval)
			} else {
				s.Watcher = api.NewWatcher(s, *snapshotInterval)
			}
		}
		return s
	}

	// Tab factory + path resolver for dynamically opening additional repos.
	// The resolver is one ~20ms local / ~440ms SSH round trip that does
	// validation + canonicalization + dedup key in one call.
	var newTab api.TabFactory
	var resolve api.TabResolve
	if sshRunner == nil {
		newTab = func(root string) *api.Server {
			// root is already resolved — construct LocalRunner directly
			// instead of NewLocalRunner (would resolve again, ~20ms).
			return makeServer(&runner.LocalRunner{Binary: "jj", RepoDir: root}, root, root, false)
		}
		resolve = runner.ResolveLocalTabPath
	} else {
		newTab = func(root string) *api.Server {
			// ForRepo: the tab shares the startup runner's shell check, so
			// it isn't repeated for each tab once it has passed.
			return makeServer(sshRunner.ForRepo(root), "", root, true) // repoDir="" → SSH mode
		}
		resolve = func(path string) (string, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return sshRunner.ResolveWorkspaceRoot(ctx, path)
		}
	}

	// One-shot migrations, both host-scoped (called unconditionally in local
	// and SSH modes), both before HTTP starts so the first request sees the
	// migrated files; the mutexes inside serialize against concurrent writes
	// anyway.
	//   1. Pre-1.20 plain-JSON configs get reseeded through the teaching-
	//      comment template (values preserved via patchConfigKeys).
	//   2. Legacy machine-state keys (openTabs, recentActions) move out of
	//      config.json into state.json. Must run BEFORE ReadPersistedTabs
	//      (RestoreTabs, below) or existing users' tabs wouldn't restore on first launch
	//      after the upgrade.
	api.MigrateConfigIfNeeded()
	api.MigrateStateIfNeeded()

	srv := makeServer(cmdRunner, resolvedRepoDir, displayPath, sshRunner != nil)
	tm := api.NewTabManager(newTab, resolve)
	if *autoShutdown > 0 {
		tm.SetIdleShutdown(*autoShutdown)
	}
	if sshRunner != nil {
		tm.Mode = "ssh"
		tm.Host = sshHost // filter: two --remote sessions on different hosts share one config
	} else {
		tm.Mode = "local"
	}
	tm.AddTab(srv, displayPath)

	// Restore tabs persisted from the last session. Best-effort: a moved or
	// deleted repo logs and is skipped. Each restore goes through resolve()
	// which re-validates and re-canonicalizes (handles symlink changes).
	// Mode+Host filter ensures a local session doesn't try to open ssh
	// paths, and an ssh session on hostA doesn't try to open hostB's paths
	// (both would either fail or, worse, silently open the wrong repo if
	// the path happens to exist).
	tm.RestoreTabs()

	// Serve frontend assets. The handler is build-tag-selected:
	//   `go build -tags embed` → embeds frontend-dist (release path)
	//   default                → static help page pointing at release binaries
	// "/" (all-methods subtree), not "GET /" — Go 1.22 ServeMux rejects
	// patterns where neither is strictly more specific, and "GET /" is
	// method-narrower but path-wider than "/tab/{id}/" → register panic.
	tm.Mux.Handle("/", frontendHandler(tm.Run()))

	listener, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatalf("failed to listen: %v", err)
	}

	url := fmt.Sprintf("http://%s", listener.Addr().String())
	fmt.Printf("lightjj v%s listening on %s\n", resolvedVersion(), url)
	if hosts := hostPolicy.Hosts(); len(hosts) > 0 {
		sort.Strings(hosts)
		// Loud on purpose: the flag exists for reverse proxies the user may not
		// control, and lightjj has no authentication of its own.
		fmt.Fprintf(os.Stderr, "lightjj: WARNING: also accepting requests addressed to %s. lightjj has no authentication — anyone who can reach it through that name can run jj commands (including rewriting history) and write files in the open repos. Bind address is still %s.\n",
			strings.Join(hosts, ", "), listener.Addr().String())
	}

	// Agent-discovery metadata. Best-effort — sessionFile is "" on error and
	// os.Remove("") is a harmless ENOENT. addr is normalized to a dialable form:
	// a wildcard bind ("[::]:N", "0.0.0.0:N") would be unconnectable, and the
	// HostPolicy middleware rejects non-localhost Host headers anyway (the
	// CLI is loopback-only regardless of --allowed-host).
	var port int
	dialAddr := listener.Addr().String()
	if tcp, ok := listener.Addr().(*net.TCPAddr); ok {
		port = tcp.Port
		if tcp.IP.IsUnspecified() {
			dialAddr = fmt.Sprintf("localhost:%d", port)
		}
	}
	// The tab list (tab 0 included) rides along so an agent whose cwd is in
	// a non-launch tab's repo can still discover this instance; the writer
	// re-snapshots tm.TabRefs() on every open/close via tm.OnTabsChange.
	session := newSessionWriter(sessionInfo{
		PID:       os.Getpid(),
		Addr:      dialAddr,
		Port:      port,
		RepoDir:   displayPath,
		Mode:      tm.Mode,
		StartedAt: time.Now().UnixMilli(),
		Version:   resolvedVersion(),
		Run:       tm.Run(),
	}, func() []sessionTab { return sessionTabsOf(tm.TabRefs()) })
	session.Update()
	tm.OnTabsChange = session.Update

	if !*noBrowser {
		openBrowser(url)
	}

	httpServer := &http.Server{
		Handler:           hostPolicy.Middleware(api.Gzip(tm.Handler())),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	// On a signal or the idle shutdown: let the requests that write (a push, a
	// rebase, a file save) finish first, refusing new ones, then close watchers
	// across all tabs (which ends the event streams) and let every response
	// leave before exiting: a write counts as done when its tab handler returns,
	// before the gzip writer and net/http have sent its answer. A second signal
	// ends the aliases that still run and exits, a third exits at once.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	// The terminal was closed: lightjj ends at once, as it would without this,
	// but not before its aliases and what they left running, which this signal
	// doesn't reach. Under nohup it stays ignored.
	if !signal.Ignored(syscall.SIGHUP) {
		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		go func() {
			<-hup
			session.Remove()
			tm.HangUp()
			os.Exit(1)
		}()
	}
	shutDown := make(chan struct{})
	go func() {
		defer close(shutDown)
		// Ctrl-C reaches only lightjj too. What aliases left running gets it here;
		// an alias still at work is waited for, and what it leaves gets it then: that
		// can hold the alias's output, and so the wait.
		passOn := func() {}
		select {
		case sig := <-sigCh:
			if sig == syscall.SIGINT {
				passOn = func() { tm.SignalLeft(syscall.SIGINT) }
				go func() {
					for ; ; time.Sleep(100 * time.Millisecond) {
						passOn()
					}
				}()
			}
		case <-tm.ShutdownCh:
		}
		session.Remove()
		go func() {
			<-sigCh
			log.Printf("shutting down: second signal, exiting now")
			go func() {
				<-sigCh
				os.Exit(1)
			}()
			tm.StopAliases()
			passOn()
			os.Exit(1)
		}()
		tm.Drain(api.ShutdownWait)
		passOn() // to what an alias left that ended just now
		tm.Shutdown()
		ctx, cancel := context.WithTimeout(context.Background(), responsesWait)
		defer cancel()
		if err := httpServer.Shutdown(ctx); err != nil {
			log.Printf("shutting down: responses still open after %v, exiting without them", responsesWait)
		}
	}()

	if err := httpServer.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server error: %v", err)
	}
	<-shutDown // Serve returns as soon as Shutdown begins; the responses haven't left yet
}

// responsesWait bounds how long shutdown waits, after the writes have ended,
// for the responses still being sent (and reads still being answered).
const responsesWait = 5 * time.Second

// remoteRoot canonicalizes the --remote path to the jj workspace root on the
// remote: two startup round trips, the runner's shell check and then the
// resolve. Makes tab-dedup work (findByPath compares canonical paths), and a
// ~/ path reaches later commands as an absolute one. It fails only when lightjj
// can't work on the host at all, before anything else runs there: the remote
// changed the check's command (ErrLoginShell) or refused it (ErrRemoteRefused).
// Anything else, a connection that failed (ssh's own exit status 255) or a path
// that isn't a jj repo, falls back to the raw path, and the first request
// reports it.
func remoteRoot(r *runner.SSHRunner, rawPath string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	canonical, err := r.ResolveWorkspaceRoot(ctx, rawPath)
	if errors.Is(err, runner.ErrLoginShell) || errors.Is(err, runner.ErrRemoteRefused) {
		return "", err
	}
	if err != nil {
		return rawPath, nil
	}
	return canonical, nil
}

// hostList is the repeatable, comma-separated --allowed-host flag value.
// Entries are split only; api.NewHostPolicy owns validation, so an empty
// segment ("a,,b" or a trailing comma) is kept and rejected there.
type hostList []string

func (h *hostList) String() string { return strings.Join(*h, ",") }
func (h *hostList) Set(v string) error {
	*h = append(*h, strings.Split(v, ",")...)
	return nil
}

func openBrowser(url string) {
	switch runtime.GOOS {
	case "darwin":
		_ = exec.Command("open", url).Start()
	case "linux":
		_ = exec.Command("xdg-open", url).Start()
	case "windows":
		_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	}
}

// parseRemoteSpec parses "user@host:/path" into host and path parts. It
// splits at the first colon outside [...], as scp does: a path may hold a
// colon, a host can't. An IPv6 address goes in brackets (user@[::1]:/path),
// which are dropped, as scp drops them: ssh doesn't take them.
func parseRemoteSpec(spec string) (host string, path string, err error) {
	idx, inBrackets := -1, false
	for i := 0; i < len(spec) && idx == -1; i++ {
		switch spec[i] {
		case '[':
			inBrackets = true
		case ']':
			inBrackets = false
		case ':':
			if !inBrackets {
				idx = i
			}
		}
	}
	if idx == -1 {
		return "", "", fmt.Errorf("expected format user@host:/path, got %q", spec)
	}
	host = spec[:idx]
	path = spec[idx+1:]
	if at := strings.LastIndex(host, "@") + 1; strings.HasPrefix(host[at:], "[") && strings.HasSuffix(host, "]") {
		host = host[:at] + host[at+1:len(host)-1]
	}
	if host == "" || path == "" {
		return "", "", fmt.Errorf("expected format user@host:/path, got %q", spec)
	}
	if strings.HasPrefix(host, "-") {
		return "", "", fmt.Errorf("host must not start with '-': %q", host)
	}
	return host, path, nil
}
