package neatlogs

import (
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/neatlogs/neatlogs-go/internal/attributes"
)

const (
	testSHA      = "0123456789abcdef0123456789abcdef01234567"
	otherTestSHA = "fedcba9876543210fedcba9876543210fedcba98"
)

func envMap(values map[string]string) vcsEnv {
	return func(key string) string { return values[key] }
}

func noBuildInfo() (*debug.BuildInfo, bool) { return nil, false }

func stampedBuild(sha, modified string) func() (*debug.BuildInfo, bool) {
	return func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Settings: []debug.BuildSetting{
			{Key: "vcs", Value: "git"},
			{Key: "vcs.revision", Value: sha},
			{Key: "vcs.modified", Value: modified},
		}}, true
	}
}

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
	got := detectVCS(testSHA, vcsInfo{}, sources(t, map[string]string{
		"GITLAB_CI":         "true",
		"CI_COMMIT_SHA":     testSHA,
		"CI_REPOSITORY_URL": "https://gitlab-ci-token:secret@gitlab.com/g/agent.git",
		"CI_PROJECT_URL":    "https://gitlab.com/g/agent",
	}, ""))
	if got.repository != "https://gitlab.com/g/agent" {
		t.Fatalf("repository = %q", got.repository)
	}
}

func TestLaunchFolderAndCIJobAreNotEvidence(t *testing.T) {
	dir := t.TempDir()
	fakeRepo(t, dir, "ref: refs/heads/main\n", map[string]string{"refs/heads/main": testSHA}, "git@github.com:acme/agent.git")
	src := sources(t, map[string]string{
		"GITHUB_ACTIONS":    "true",
		"GITHUB_SHA":        testSHA,
		"GITHUB_REF_NAME":   "42/merge",
		"GITHUB_SERVER_URL": "https://github.com",
		"GITHUB_REPOSITORY": "acme/agent",
	}, dir)
	if got := detectVCS("", vcsInfo{}, src); got != (vcsInfo{}) {
		t.Fatalf("an unstamped binary was given a commit: %+v", got)
	}

	src.buildInfo = stampedBuild(otherTestSHA, "false")
	if got, want := detectVCS("", vcsInfo{}, src), (vcsInfo{revision: otherTestSHA, source: "go_buildinfo"}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	// The same commit: its branch and repository belong to the binary too.
	src.cwd = t.TempDir()
	src.buildInfo = stampedBuild(testSHA, "false")
	want := vcsInfo{revision: testSHA, source: "go_buildinfo", branch: "42/merge", repository: "https://github.com/acme/agent"}
	if got := detectVCS("", vcsInfo{}, src); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestPrecedenceReleaseDeclaredBuildInfoHost(t *testing.T) {
	src := sources(t, map[string]string{"RENDER": "true", "RENDER_GIT_COMMIT": strings.Repeat("b", 40)}, "")
	if got := detectVCS("", vcsInfo{}, src); got.source != "render" {
		t.Fatalf("source = %q, want render", got.source)
	}

	src.buildInfo = stampedBuild(strings.Repeat("d", 40), "true")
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
	// The declared repository belongs to another commit than the release, or to none.
	for _, revision := range []string{declared.revision, "", testSHA[:7]} {
		declared.revision = revision
		if got, want := detectVCS(testSHA, declared, src), (vcsInfo{revision: testSHA, source: "release"}); got != want {
			t.Fatalf("declared %q: got %+v, want %+v", revision, got, want)
		}
	}
}

func TestExportedRepositoryNeverKeepsCredentials(t *testing.T) {
	ctx := context.Background()
	t.Setenv("NEATLOGS_DISABLE_EXPORT", "")
	t.Setenv("NEATLOGS_VCS_DETECT", "false")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "vcs.repository.url.full=https://user:tok_secret@github.com/acme/agent.git,team=support")
	// Declared without a commit, so it is not known to be the release's repository.
	for release, repository := range map[string]string{"": "https://github.com/acme/agent", testSHA: ""} {
		sink := tracetest.NewInMemoryExporter()
		runtime, _, _, err := buildSDKRuntime(ctx, Config{WorkflowName: "vcs", Release: release}, initOptions{exporter: sink})
		if err != nil {
			t.Fatal(err)
		}
		_, span := runtime.provider.Tracer("app").Start(ctx, "s")
		span.End()
		if err := runtime.provider.ForceFlush(ctx); err != nil {
			t.Fatal(err)
		}
		spans := sink.GetSpans()
		if len(spans) == 0 {
			t.Fatal("nothing was exported")
		}
		for _, span := range spans {
			attrs := map[string]string{}
			for _, kv := range span.Resource.Attributes() {
				attrs[string(kv.Key)] = kv.Value.Emit()
			}
			if attrs[vcsRepositoryKey] != repository || attrs[vcsRevisionKey] != release || attrs["team"] != "support" {
				t.Fatalf("release %q: %v", release, attrs)
			}
		}
		_ = runtime.provider.Shutdown(ctx)
	}
}

func TestRepositoryURLOnASpanIsCleaned(t *testing.T) {
	step := attribute.Int("step", 1)
	for raw, want := range map[string][]attribute.KeyValue{
		"https://user:tok_secret@github.com/acme/agent.git": {step, attribute.String(vcsRepositoryKey, "https://github.com/acme/agent")},
		"/srv/repos/agent": {step},
	} {
		got := exportableAttributes([]attribute.KeyValue{step, attribute.String(vcsRepositoryKey, raw)})
		if !slices.Equal(got, want) {
			t.Errorf("%q: got %v, want %v", raw, got, want)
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
	src := sources(t, map[string]string{
		"NEATLOGS_VCS_DETECT": "false", "RENDER": "true", "RENDER_GIT_COMMIT": strings.Repeat("a", 40),
	}, "")
	src.buildInfo = stampedBuild(strings.Repeat("d", 40), "false")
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
	got := readLocalGit(nested)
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

func writeIndex(t *testing.T, gitDir string, names ...string) {
	t.Helper()
	index := binary.BigEndian.AppendUint32([]byte("DIRC"), 2)
	index = binary.BigEndian.AppendUint32(index, uint32(len(names)))
	for _, name := range names {
		entry := binary.BigEndian.AppendUint16(make([]byte, 60), uint16(len(name)))
		entry = append(entry, name...)
		index = append(index, append(entry, make([]byte, 8-len(entry)%8)...)...)
	}
	writeFile(t, filepath.Join(gitDir, "index"), string(index)+strings.Repeat("\x00", 20))
}

func TestSourceFileInARepositoryNamesTheCommitThatTracksIt(t *testing.T) {
	t.Setenv("NEATLOGS_VCS_DETECT", "")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeIndex(t, fakeRepo(t, root, testSHA+"\n", nil, ""), "services/dm/route.go")
	tracked, generated := filepath.Join(root, "services", "dm", "route.go"), filepath.Join(root, "services", "dm", "gen.go")
	writeFile(t, tracked, "package dm\n")
	writeFile(t, generated, "package dm\n")

	if got, want := repositoryFile(tracked), (sourceFile{"services/dm/route.go", testSHA}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if got, want := repositoryFile(generated), (sourceFile{path: "services/dm/gen.go"}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for _, file := range []string{"/build/agent/dm/route.go", "github.com/acme/agent/dm/route.go"} {
		if got := repositoryFile(file); got != (sourceFile{}) {
			t.Fatalf("%s: %+v", file, got)
		}
	}
	t.Setenv("NEATLOGS_VCS_DETECT", "false")
	if got := repositoryFile(tracked); got != (sourceFile{}) {
		t.Fatalf("read while disabled: %+v", got)
	}
}

func TestSourceFileWithoutARepositoryStartsAtTheModule(t *testing.T) {
	info := &debug.BuildInfo{
		Path: "github.com/acme/agent/cmd/server",
		Main: debug.Module{Path: "github.com/acme/agent"},
		Deps: []*debug.Module{{Path: "github.com/acme"}, {Path: "gopkg.in/acme.v2"}},
	}
	for pkg, want := range map[string]string{
		"github.com/acme/agent/internal/dm": "internal/dm/route.go",
		"github.com/acme/agent":             "route.go",
		"main":                              "cmd/server/route.go",
		"gopkg.in/acme%2ev2/dm":             "dm/route.go",
		"example.com/elsewhere/dm":          "example.com/elsewhere/dm/route.go",
	} {
		if got := moduleFile(pkg, "route.go", info); got != want {
			t.Errorf("%s: got %q, want %q", pkg, got, want)
		}
	}
	if got := moduleFile("main", "main.go", nil); got != "main.go" {
		t.Errorf("no build information: %q", got)
	}
}

func TestExportedSourcePathsAreNeverAbsolute(t *testing.T) {
	for raw, want := range map[string]string{
		"dm/route.go": "dm/route.go", "/srv/secret/route.go": "route.go", "../route.go": "", `C:\srv\route.go`: "", "~/route.go": "",
	} {
		for _, key := range []string{codeFilePathKey, "code.file.path", "code.filepath"} {
			var expected []attribute.KeyValue
			if want != "" {
				expected = append(expected, attribute.String(key, want))
			}
			if got := exportableAttributes([]attribute.KeyValue{attribute.String(key, raw)}); !slices.Equal(got, expected) {
				t.Errorf("%s=%q: got %v, want %v", key, raw, got, expected)
			}
		}
	}
}

// exportedSpan sends one span through the normalizing exporter.
func exportedSpan(t *testing.T, res *resource.Resource, mask MaskFunc, attrs ...attribute.KeyValue) tracetest.SpanStub {
	t.Helper()
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	stub := tracetest.SpanStub{Name: "s", Resource: res, Attributes: attrs}
	exporter := &normalizingExporter{next: sink, mapper: attributes.Default(), mask: mask}
	if err := exporter.ExportSpans(ctx, []sdktrace.ReadOnlySpan{stub.Snapshot()}); err != nil {
		t.Fatal(err)
	}
	return sink.GetSpans()[0]
}

func TestOnlyAFileInTheExportedCommitIsConfirmed(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("NEATLOGS_VCS_DETECT", "")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		cmd.Dir = root
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	git("init", "-q", "-b", "main")
	for _, name := range []string{"committed.go", "unanswered.go"} {
		writeFile(t, filepath.Join(root, name), "package agent\n")
	}
	git("add", ".")
	git("commit", "-q", "-m", root)
	writeFile(t, filepath.Join(root, "staged.go"), "package agent\n")
	git("add", "staged.go")
	commit := git("rev-parse", "HEAD")

	confirmed := func(name, exported string) string {
		t.Helper()
		file := repositoryFile(filepath.Join(root, name))
		if file != (sourceFile{path: name, revision: commit}) {
			t.Fatalf("%s: %+v", name, file)
		}
		span := exportedSpan(t, resource.NewSchemaless(attribute.String(vcsRevisionKey, exported)), nil,
			attribute.String(codeFilePathKey, file.path), attribute.String(codeFileRevisionKey, file.revision))
		if got := attributeText(span.Attributes, codeFilePathKey); got != name {
			t.Fatalf("path = %q, want %q", got, name)
		}
		return attributeText(span.Attributes, codeFileRevisionKey)
	}
	if got := confirmed("committed.go", commit); got != commit {
		t.Fatalf("committed file confirmed by %q", got)
	}
	// In the index, but not in the commit the trace reports.
	if got := confirmed("staged.go", commit); got != "" {
		t.Fatalf("staged file confirmed by %q", got)
	}
	// In a commit, but not the one the trace reports.
	if got := confirmed("committed.go", otherTestSHA); got != "" {
		t.Fatalf("another commit's file confirmed by %q", got)
	}
	t.Setenv("PATH", "")
	if got := confirmed("unanswered.go", commit); got != "" {
		t.Fatalf("confirmed by %q without git", got)
	}
}

func TestAResourceReplacedByTheMaskIsCleaned(t *testing.T) {
	unsafe := []attribute.KeyValue{
		attribute.String(codeFilePathKey, "/srv/secret/route.go"),
		attribute.String(codeFileRevisionKey, testSHA),
		attribute.String(vcsRepositoryKey, "https://user:tok_secret@github.com/acme/agent.git"),
		attribute.String("team", "support"),
	}
	want := []attribute.KeyValue{
		attribute.String(codeFilePathKey, "route.go"),
		attribute.String("team", "support"),
		attribute.String(vcsRepositoryKey, "https://github.com/acme/agent"),
	}
	mask := func(_ context.Context, data SpanData) (*SpanData, error) {
		data.Resource = unsafe
		return &data, nil
	}
	for name, span := range map[string]tracetest.SpanStub{
		"as created":       exportedSpan(t, resource.NewSchemaless(unsafe...), nil),
		"replaced by mask": exportedSpan(t, resource.NewSchemaless(), mask),
	} {
		if got := span.Resource.Attributes(); !slices.Equal(got, want) {
			t.Errorf("%s: %v", name, got)
		}
	}
}
