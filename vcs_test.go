package neatlogs

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

const (
	testSHA      = "0123456789abcdef0123456789abcdef01234567"
	otherTestSHA = "fedcba9876543210fedcba9876543210fedcba98"
)

func envMap(values map[string]string) vcsEnv {
	return func(key string) string { return values[key] }
}

func noBuildInfo() (*debug.BuildInfo, bool) { return nil, false }

func sources(t *testing.T, env map[string]string, cwd string) vcsSources {
	t.Helper()
	if cwd == "" {
		cwd = t.TempDir()
	}
	return vcsSources{env: envMap(env), cwd: cwd, buildInfo: noBuildInfo}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func fakeRepo(t *testing.T, root, head string, refs map[string]string, origin string) string {
	t.Helper()
	gitDir := filepath.Join(root, ".git")
	writeFile(t, filepath.Join(gitDir, "HEAD"), head)
	for ref, sha := range refs {
		writeFile(t, filepath.Join(gitDir, filepath.FromSlash(ref)), sha+"\n")
	}
	if origin != "" {
		writeFile(t, filepath.Join(gitDir, "config"),
			"[core]\n\tbare = false\n[remote \"origin\"]\n\turl = "+origin+"\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n")
	}
	return gitDir
}

func TestNormalizeRepositoryURLDropsCredentials(t *testing.T) {
	cases := map[string]string{
		"git@github.com:acme/agent.git":                               "https://github.com/acme/agent",
		"https://x-access-token:ghs_secret@github.com/acme/agent.git": "https://github.com/acme/agent",
		"https://gitlab-ci-token:secret@gitlab.com/g/sub/agent.git":   "https://gitlab.com/g/sub/agent",
		"ssh://git@github.com:22/acme/agent.git":                      "https://github.com/acme/agent",
		"file:///srv/repos/agent.git":                                 "",
		"/srv/repos/agent":                                            "",
		"":                                                            "",
	}
	for raw, want := range cases {
		if got := normalizeRepositoryURL(raw); got != want {
			t.Errorf("normalizeRepositoryURL(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestOnlyFullCommitSHAsAreAccepted(t *testing.T) {
	for value, want := range map[string]string{
		testSHA: testSHA, strings.ToUpper(testSHA): testSHA, testSHA[:7]: "", "v1.2.3": "",
	} {
		if got := validCommitSHA(value); got != want {
			t.Errorf("validCommitSHA(%q) = %q, want %q", value, got, want)
		}
	}
}

func TestPlatformCommitNeedsItsMarker(t *testing.T) {
	env := map[string]string{"VERCEL_GIT_COMMIT_SHA": testSHA, "GIT_COMMIT": otherTestSHA}
	if got := detectVCS("", vcsInfo{}, sources(t, env, "")); got.revision != "" {
		t.Fatalf("unmarked variables were trusted: %+v", got)
	}
	env["VERCEL"] = "1"
	env["VERCEL_GIT_COMMIT_REF"] = "main"
	env["VERCEL_GIT_PROVIDER"] = "github"
	env["VERCEL_GIT_REPO_OWNER"] = "acme"
	env["VERCEL_GIT_REPO_SLUG"] = "agent"
	got := detectVCS("", vcsInfo{}, sources(t, env, ""))
	want := vcsInfo{revision: testSHA, source: "vercel", branch: "main", repository: "https://github.com/acme/agent"}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestGitLabRepositoryNeverComesFromTheTokenURL(t *testing.T) {
	got := detectVCS("", vcsInfo{}, sources(t, map[string]string{
		"GITLAB_CI":         "true",
		"CI_COMMIT_SHA":     testSHA,
		"CI_REPOSITORY_URL": "https://gitlab-ci-token:secret@gitlab.com/g/agent.git",
		"CI_PROJECT_URL":    "https://gitlab.com/g/agent",
	}, ""))
	if got.repository != "https://gitlab.com/g/agent" {
		t.Fatalf("repository = %q", got.repository)
	}
}

func TestGitHubPullRequestNamesTheMergeCommitThatRan(t *testing.T) {
	got := detectVCS("", vcsInfo{}, sources(t, map[string]string{
		"GITHUB_ACTIONS":    "true",
		"GITHUB_EVENT_NAME": "pull_request",
		"GITHUB_SHA":        testSHA,
		"GITHUB_HEAD_REF":   "fix/retry",
		"GITHUB_REF_NAME":   "42/merge",
		"GITHUB_SERVER_URL": "https://github.com",
		"GITHUB_REPOSITORY": "acme/agent",
	}, ""))
	want := vcsInfo{revision: testSHA, source: "github_actions", branch: "42/merge", repository: "https://github.com/acme/agent"}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestCheckoutBeatsACIVariableForAnotherCommitAndRepository(t *testing.T) {
	dir := t.TempDir()
	fakeRepo(t, dir, "ref: refs/heads/main\n", map[string]string{"refs/heads/main": testSHA}, "git@github.com:fork/agent.git")
	got := detectVCS("", vcsInfo{}, sources(t, map[string]string{
		"GITHUB_ACTIONS":    "true",
		"GITHUB_SHA":        otherTestSHA,
		"GITHUB_SERVER_URL": "https://github.com",
		"GITHUB_REPOSITORY": "acme/workflows",
	}, dir))
	if got.revision != testSHA || got.source != "git" || got.repository != "https://github.com/fork/agent" {
		t.Fatalf("got %+v", got)
	}
}

func TestPrecedenceReleaseDeclaredBuildInfoCheckoutPlatform(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{"CIRCLECI": "true", "CIRCLE_SHA1": strings.Repeat("b", 40)}
	src := sources(t, env, dir)
	if got := detectVCS("", vcsInfo{}, src); got.source != "circleci" {
		t.Fatalf("source = %q, want circleci", got.source)
	}

	fakeRepo(t, dir, "ref: refs/heads/main\n", map[string]string{"refs/heads/main": strings.Repeat("a", 40)}, "")
	if got := detectVCS("", vcsInfo{}, src); got.source != "git" {
		t.Fatalf("source = %q, want git", got.source)
	}

	src.buildInfo = func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Settings: []debug.BuildSetting{
			{Key: "vcs", Value: "git"},
			{Key: "vcs.revision", Value: strings.Repeat("d", 40)},
			{Key: "vcs.modified", Value: "true"},
		}}, true
	}
	if got := detectVCS("", vcsInfo{}, src); got.source != "go_buildinfo" || !got.dirty {
		t.Fatalf("build info not used: %+v", got)
	}
	if got := detectVCS(strings.Repeat("d", 40), vcsInfo{}, src); got.source != "release" || !got.dirty {
		t.Fatalf("release built from modified files: %+v", got)
	}

	declared := vcsInfo{revision: strings.Repeat("c", 40), repository: "https://github.com/acme/agent"}
	if got := detectVCS("v2.4.0", declared, src); got.source != "otel" || got.repository != declared.repository {
		t.Fatalf("declared commit not used: %+v", got)
	}
	// The declared repository belongs to another commit than the release.
	if got := detectVCS(testSHA, declared, src); got.revision != testSHA || got.source != "release" || got.repository != "" {
		t.Fatalf("explicit release not preferred: %+v", got)
	}
}

func TestExportedRepositoryNeverKeepsCredentials(t *testing.T) {
	t.Setenv("NEATLOGS_VCS_DETECT", "false")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "vcs.repository.url.full=https://user:tok_secret@github.com/acme/agent.git,team=support")
	for _, release := range []string{"", testSHA} {
		attrs := map[string]string{}
		for _, kv := range buildResource(context.Background(), Config{WorkflowName: "vcs", Release: release}, false).Attributes() {
			if strings.Contains(kv.Value.Emit(), "tok_secret") {
				t.Fatalf("release %q: %s = %q", release, kv.Key, kv.Value.Emit())
			}
			attrs[string(kv.Key)] = kv.Value.Emit()
		}
		if attrs[vcsRepositoryKey] != "https://github.com/acme/agent" || attrs["team"] != "support" {
			t.Fatalf("release %q: %v", release, attrs)
		}
	}
}

func TestChangedReleaseIsNotIgnoredByARunningProvider(t *testing.T) {
	ctx := context.Background()
	cfg := Config{WorkflowName: "release", DisableExport: true, Release: testSHA}
	shutdown, err := Init(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(ctx)
	if _, err := Init(ctx, cfg); err != nil {
		t.Fatalf("same release: %v", err)
	}
	cfg.Release = otherTestSHA
	if _, err := Init(ctx, cfg); err == nil {
		t.Fatal("a different release reused the running provider")
	}
}

func TestAutoDetectionCanBeTurnedOff(t *testing.T) {
	dir := t.TempDir()
	fakeRepo(t, dir, "ref: refs/heads/main\n", map[string]string{"refs/heads/main": strings.Repeat("a", 40)}, "")
	src := sources(t, map[string]string{"NEATLOGS_VCS_DETECT": "false"}, dir)
	if got := detectVCS("", vcsInfo{}, src); got.revision != "" {
		t.Fatalf("detected while disabled: %+v", got)
	}
	if got := detectVCS(testSHA, vcsInfo{}, src); got.source != "release" {
		t.Fatalf("explicit release ignored: %+v", got)
	}
}

func TestGitFilesAreReadWithoutAGitBinary(t *testing.T) {
	root := t.TempDir()
	gitDir := fakeRepo(t, root, "ref: refs/heads/main\n", nil, "https://x-access-token:ghs_secret@github.com/acme/agent.git")
	writeFile(t, filepath.Join(gitDir, "packed-refs"), "# pack-refs with: peeled\n"+testSHA+" refs/heads/main\n")
	nested := filepath.Join(root, "cmd", "agent")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	got := detectVCS("", vcsInfo{}, sources(t, map[string]string{}, nested))
	if got.revision != testSHA || got.branch != "main" || got.repository != "https://github.com/acme/agent" {
		t.Fatalf("got %+v", got)
	}
}

func TestLinkedWorktreeAndDetachedHead(t *testing.T) {
	root := t.TempDir()
	main := filepath.Join(root, "main")
	gitDir := fakeRepo(t, main, testSHA+"\n", nil, "git@github.com:acme/agent.git")
	if got := readLocalGit(main); got.revision != testSHA || got.branch != "" {
		t.Fatalf("detached HEAD: %+v", got)
	}
	worktreeGit := filepath.Join(gitDir, "worktrees", "wt")
	writeFile(t, filepath.Join(worktreeGit, "HEAD"), "ref: refs/heads/feature\n")
	writeFile(t, filepath.Join(worktreeGit, "commondir"), "../..\n")
	writeFile(t, filepath.Join(gitDir, "refs", "heads", "feature"), otherTestSHA+"\n")
	checkout := filepath.Join(root, "wt")
	writeFile(t, filepath.Join(checkout, ".git"), "gitdir: "+worktreeGit+"\n")
	got := readLocalGit(checkout)
	if got.revision != otherTestSHA || got.branch != "feature" || got.repository != "https://github.com/acme/agent" {
		t.Fatalf("worktree: %+v", got)
	}
}

func TestRepositoryIsOnlyBorrowedFromACheckoutAtTheSameCommit(t *testing.T) {
	dir := t.TempDir()
	fakeRepo(t, dir, "ref: refs/heads/main\n", map[string]string{"refs/heads/main": testSHA}, "git@github.com:acme/agent.git")
	src := sources(t, map[string]string{}, dir)
	if got := detectVCS(testSHA, vcsInfo{}, src); got.repository != "https://github.com/acme/agent" {
		t.Fatalf("same commit: %+v", got)
	}
	if got := detectVCS(otherTestSHA, vcsInfo{}, src); got.repository != "" {
		t.Fatalf("borrowed from another commit: %+v", got)
	}
}

func TestDirtyCheckSeesUncommittedChanges(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	git("init", "-q", "-b", "main")
	writeFile(t, filepath.Join(dir, "agent.go"), "package agent\n")
	git("add", "agent.go")
	git("commit", "-q", "-m", "init")
	writeFile(t, filepath.Join(dir, "agent.go"), "package agent // edited\n")

	found := detectVCS("", vcsInfo{}, sources(t, map[string]string{}, dir))
	deadline := time.Now().Add(5 * time.Second)
	for !vcsKnownDirty(found.revision) {
		if time.Now().After(deadline) {
			t.Fatal("uncommitted change not seen")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Untracked files and later edits are not checked, so nothing is reported.
	git("checkout", "-q", "agent.go")
	writeFile(t, filepath.Join(dir, "untracked.go"), "package agent\n")
	detectVCS("", vcsInfo{}, sources(t, map[string]string{}, dir))
	time.Sleep(500 * time.Millisecond)
	if vcsKnownDirty(found.revision) {
		t.Fatal("clean files reported as changed")
	}
}

func TestApplicationFrames(t *testing.T) {
	cases := []struct {
		frame runtime.Frame
		want  bool
	}{
		{runtime.Frame{Function: "main.handle", File: "/srv/app/main.go"}, true},
		{runtime.Frame{Function: "github.com/acme/agent/dm.Route", File: "/srv/app/dm/route.go"}, true},
		{runtime.Frame{Function: "github.com/acme/agent/dm.Route", File: "github.com/acme/agent/dm/route.go"}, true},
		{runtime.Frame{Function: "github.com/neatlogs/neatlogs-go.StartProviderSpan", File: "/srv/sdk/autoroot.go"}, false},
		{runtime.Frame{Function: "github.com/neatlogs/neatlogs-go/contrib/genai.Wrap", File: "/srv/sdk/contrib/genai/wrap.go"}, false},
		{runtime.Frame{Function: "google.golang.org/genai.(*Models).GenerateContent", File: "/go/pkg/mod/google.golang.org/genai@v1.30.0/models.go"}, false},
		{runtime.Frame{Function: "google.golang.org/genai.(*Models).GenerateContent", File: "google.golang.org/genai@v1.30.0/models.go"}, false},
		{runtime.Frame{Function: "go.opentelemetry.io/otel/sdk/trace.(*tracer).Start", File: "/work/otel/sdk/trace/tracer.go"}, false},
		{runtime.Frame{Function: "net/http.(*Client).Do", File: filepath.Join(runtime.GOROOT(), "src", "net", "http", "client.go")}, false},
		{runtime.Frame{Function: "net/http.(*Client).Do", File: "net/http/client.go"}, false},
		{runtime.Frame{Function: "github.com/acme/agent/dm.Route", File: "/srv/app/vendor/github.com/x/y/z.go"}, false},
	}
	for _, c := range cases {
		if got := isApplicationFrame(c.frame); got != c.want {
			t.Errorf("isApplicationFrame(%s @ %s) = %v, want %v", c.frame.Function, c.frame.File, got, c.want)
		}
	}
}
