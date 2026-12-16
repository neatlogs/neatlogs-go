package neatlogs

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
)

// Which commit of the application's own repository this process is running.
// Sources, first match wins: an explicit Release that is a full commit SHA
// (Config.Release / NEATLOGS_RELEASE), OTEL_RESOURCE_ATTRIBUTES, a hosting or
// CI platform's commit variable (trusted only when that platform's own marker
// variable is set), the VCS stamp Go writes into the binary, then the .git
// directory above the working directory.
const (
	vcsRevisionKey   = "vcs.ref.head.revision"
	vcsBranchKey     = "vcs.ref.head.name"
	vcsRepositoryKey = "vcs.repository.url.full"
	vcsDirtyKey      = "neatlogs.vcs.dirty"
	vcsSourceKey     = "neatlogs.vcs.source"
	releaseKey       = "neatlogs.provenance.release"

	vcsMaxFileBytes  = 1 << 20
	vcsDirtyTimeout  = 2 * time.Second
	vcsMaxTextLength = 1024
)

var (
	commitSHAPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	scpRemotePattern = regexp.MustCompile(`^(?:[^@/\s]+@)?([A-Za-z0-9.-]+):([^/\s][^\s]*)$`)

	vcsDirtyMu     sync.Mutex
	vcsDirtyChecks = map[string]*bool{}
)

type vcsInfo struct {
	revision, branch, repository, source string
	dirty                                *bool
	root                                 string
}

func (v vcsInfo) attributes() []attribute.KeyValue {
	if v.revision == "" {
		return nil
	}
	attrs := []attribute.KeyValue{
		attribute.String(vcsRevisionKey, v.revision),
		attribute.String(vcsSourceKey, v.source),
	}
	if v.branch != "" {
		attrs = append(attrs, attribute.String(vcsBranchKey, v.branch))
	}
	if v.repository != "" {
		attrs = append(attrs, attribute.String(vcsRepositoryKey, v.repository))
	}
	if v.dirty != nil {
		attrs = append(attrs, attribute.Bool(vcsDirtyKey, *v.dirty))
	}
	return attrs
}

func validCommitSHA(value string) string {
	cleaned := strings.ToLower(strings.TrimSpace(value))
	if commitSHAPattern.MatchString(cleaned) {
		return cleaned
	}
	return ""
}

func vcsText(value string) string {
	cleaned := strings.TrimSpace(value)
	if len(cleaned) > vcsMaxTextLength {
		return ""
	}
	return cleaned
}

// normalizeRepositoryURL returns https://host/path with credentials, port and
// .git removed, or "" when the value is not a remote repository URL.
func normalizeRepositoryURL(raw string) string {
	value := vcsText(raw)
	if value == "" {
		return ""
	}
	var host, path string
	if strings.Contains(value, "://") {
		parsed, err := url.Parse(value)
		if err != nil {
			return ""
		}
		switch strings.ToLower(parsed.Scheme) {
		case "https", "http", "ssh", "git", "git+ssh":
		default:
			return ""
		}
		host, path = parsed.Hostname(), parsed.Path
	} else {
		match := scpRemotePattern.FindStringSubmatch(value)
		if match == nil {
			return ""
		}
		host, path = match[1], match[2]
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	if host == "" || path == "" {
		return ""
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." {
			return ""
		}
	}
	return "https://" + strings.ToLower(host) + "/" + path
}

type vcsEnv func(string) string

func (env vcsEnv) marker(names ...string) bool {
	for _, name := range names {
		switch strings.ToLower(strings.TrimSpace(env(name))) {
		case "", "0", "false":
		default:
			return true
		}
	}
	return false
}

func joinRepositoryURL(parts ...string) string {
	cleaned := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.Trim(strings.TrimSpace(part), "/")
		if part == "" {
			return ""
		}
		cleaned = append(cleaned, part)
	}
	joined := strings.Join(cleaned, "/")
	if !strings.Contains(joined, "://") {
		joined = "https://" + joined
	}
	return normalizeRepositoryURL(joined)
}

func stripHeads(ref string) string {
	return strings.TrimPrefix(vcsText(ref), "refs/heads/")
}

func readSmallFile(path string) (string, bool) {
	info, err := os.Stat(path)
	if err != nil || info.Size() > vcsMaxFileBytes {
		return "", false
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return string(content), true
}

func githubActionsCommit(env vcsEnv) (string, string) {
	// On pull_request events GITHUB_SHA is a temporary merge commit: use the PR head.
	if strings.HasPrefix(env("GITHUB_EVENT_NAME"), "pull_request") {
		if content, ok := readSmallFile(env("GITHUB_EVENT_PATH")); ok {
			var event struct {
				PullRequest struct {
					Head struct {
						SHA string `json:"sha"`
					} `json:"head"`
				} `json:"pull_request"`
			}
			if json.Unmarshal([]byte(content), &event) == nil {
				return validCommitSHA(event.PullRequest.Head.SHA), vcsText(env("GITHUB_HEAD_REF"))
			}
		}
	}
	branch := vcsText(env("GITHUB_HEAD_REF"))
	if branch == "" {
		branch = vcsText(env("GITHUB_REF_NAME"))
	}
	return env("GITHUB_SHA"), branch
}

type vcsPlatform struct {
	source     string
	markers    []string
	commit     func(vcsEnv) string
	branch     func(vcsEnv) string
	repository func(vcsEnv) string
}

func envVar(name string) func(vcsEnv) string { return func(env vcsEnv) string { return env(name) } }

func envRepository(name string) func(vcsEnv) string {
	return func(env vcsEnv) string { return normalizeRepositoryURL(env(name)) }
}

var vercelHosts = map[string]string{"github": "github.com", "gitlab": "gitlab.com", "bitbucket": "bitbucket.org"}

var vcsPlatforms = []vcsPlatform{
	{
		source: "vercel", markers: []string{"VERCEL"},
		commit: envVar("VERCEL_GIT_COMMIT_SHA"), branch: envVar("VERCEL_GIT_COMMIT_REF"),
		repository: func(env vcsEnv) string {
			return joinRepositoryURL(
				vercelHosts[strings.ToLower(strings.TrimSpace(env("VERCEL_GIT_PROVIDER")))],
				env("VERCEL_GIT_REPO_OWNER"), env("VERCEL_GIT_REPO_SLUG"))
		},
	},
	{
		source: "netlify", markers: []string{"NETLIFY"},
		commit: envVar("COMMIT_REF"), branch: envVar("BRANCH"), repository: envRepository("REPOSITORY_URL"),
	},
	{
		source: "railway", markers: []string{"RAILWAY_ENVIRONMENT_NAME", "RAILWAY_ENVIRONMENT"},
		commit: envVar("RAILWAY_GIT_COMMIT_SHA"), branch: envVar("RAILWAY_GIT_BRANCH"),
		repository: func(env vcsEnv) string {
			return joinRepositoryURL("github.com", env("RAILWAY_GIT_REPO_OWNER"), env("RAILWAY_GIT_REPO_NAME"))
		},
	},
	{source: "render", markers: []string{"RENDER"}, commit: envVar("RENDER_GIT_COMMIT"), branch: envVar("RENDER_GIT_BRANCH")},
	{
		source: "heroku", markers: []string{"DYNO"},
		commit: func(env vcsEnv) string {
			if sha := validCommitSHA(env("HEROKU_BUILD_COMMIT")); sha != "" {
				return sha
			}
			return env("HEROKU_SLUG_COMMIT")
		},
	},
	{source: "aws_amplify", markers: []string{"AWS_APP_ID"}, commit: envVar("AWS_COMMIT_ID"), branch: envVar("AWS_BRANCH")},
	{
		source: "cloudflare_workers", markers: []string{"WORKERS_CI"},
		commit: envVar("WORKERS_CI_COMMIT_SHA"), branch: envVar("WORKERS_CI_BRANCH"),
	},
	{
		source: "cloudflare_pages", markers: []string{"CF_PAGES"},
		commit: envVar("CF_PAGES_COMMIT_SHA"), branch: envVar("CF_PAGES_BRANCH"),
	},
	{
		source: "github_actions", markers: []string{"GITHUB_ACTIONS"},
		commit: func(env vcsEnv) string { sha, _ := githubActionsCommit(env); return sha },
		branch: func(env vcsEnv) string { _, branch := githubActionsCommit(env); return branch },
		repository: func(env vcsEnv) string {
			return joinRepositoryURL(env("GITHUB_SERVER_URL"), env("GITHUB_REPOSITORY"))
		},
	},
	// CI_REPOSITORY_URL embeds the job token; CI_PROJECT_URL does not.
	{
		source: "gitlab_ci", markers: []string{"GITLAB_CI"},
		commit: envVar("CI_COMMIT_SHA"), branch: envVar("CI_COMMIT_REF_NAME"), repository: envRepository("CI_PROJECT_URL"),
	},
	{
		source: "circleci", markers: []string{"CIRCLECI"},
		commit: envVar("CIRCLE_SHA1"), branch: envVar("CIRCLE_BRANCH"), repository: envRepository("CIRCLE_REPOSITORY_URL"),
	},
	{
		source: "buildkite", markers: []string{"BUILDKITE"},
		commit: envVar("BUILDKITE_COMMIT"), branch: envVar("BUILDKITE_BRANCH"), repository: envRepository("BUILDKITE_REPO"),
	},
	{
		source: "aws_codebuild", markers: []string{"CODEBUILD_BUILD_ID"},
		commit:     envVar("CODEBUILD_RESOLVED_SOURCE_VERSION"),
		branch:     func(env vcsEnv) string { return stripHeads(env("CODEBUILD_WEBHOOK_HEAD_REF")) },
		repository: envRepository("CODEBUILD_SOURCE_REPO_URL"),
	},
	{
		source: "bitbucket_pipelines", markers: []string{"BITBUCKET_BUILD_NUMBER"},
		commit: envVar("BITBUCKET_COMMIT"), branch: envVar("BITBUCKET_BRANCH"), repository: envRepository("BITBUCKET_GIT_HTTP_ORIGIN"),
	},
	{
		source: "azure_pipelines", markers: []string{"TF_BUILD"},
		commit: envVar("BUILD_SOURCEVERSION"), branch: envVar("BUILD_SOURCEBRANCHNAME"), repository: envRepository("BUILD_REPOSITORY_URI"),
	},
}

func vcsFromPlatform(env vcsEnv) vcsInfo {
	for _, platform := range vcsPlatforms {
		if !env.marker(platform.markers...) {
			continue
		}
		sha := validCommitSHA(platform.commit(env))
		if sha == "" {
			continue
		}
		info := vcsInfo{revision: sha, source: platform.source}
		if platform.branch != nil {
			info.branch = vcsText(platform.branch(env))
		}
		if platform.repository != nil {
			info.repository = platform.repository(env)
		}
		return info
	}
	return vcsInfo{}
}

func vcsFromOTelResource(ctx context.Context) vcsInfo {
	values := map[string]string{}
	for _, kv := range resource.EnvironmentWithContext(ctx).Attributes() {
		values[string(kv.Key)] = kv.Value.Emit()
	}
	sha := validCommitSHA(values[vcsRevisionKey])
	if sha == "" {
		sha = validCommitSHA(values["vcs.repository.ref.revision"])
	}
	if sha == "" {
		return vcsInfo{}
	}
	return vcsInfo{
		revision: sha, source: "otel",
		branch:     vcsText(values[vcsBranchKey]),
		repository: normalizeRepositoryURL(values[vcsRepositoryKey]),
	}
}

// vcsFromBuildInfo reads the commit `go build` stamps into the main binary.
// Test binaries and `go run` builds carry no stamp.
func vcsFromBuildInfo(read func() (*debug.BuildInfo, bool)) vcsInfo {
	info, ok := read()
	if !ok || info == nil {
		return vcsInfo{}
	}
	settings := map[string]string{}
	for _, setting := range info.Settings {
		settings[setting.Key] = setting.Value
	}
	if settings["vcs"] != "git" {
		return vcsInfo{}
	}
	sha := validCommitSHA(settings["vcs.revision"])
	if sha == "" {
		return vcsInfo{}
	}
	result := vcsInfo{revision: sha, source: "go_buildinfo"}
	if modified, ok := settings["vcs.modified"]; ok {
		dirty := modified == "true"
		result.dirty = &dirty
	}
	return result
}

func findGitDir(start string) (string, string) {
	current, err := filepath.Abs(start)
	if err != nil {
		return "", ""
	}
	for {
		candidate := filepath.Join(current, ".git")
		if info, err := os.Stat(candidate); err == nil {
			if info.IsDir() {
				return current, candidate
			}
			content, _ := readSmallFile(candidate)
			if !strings.HasPrefix(content, "gitdir:") {
				return "", ""
			}
			target := strings.TrimSpace(strings.TrimPrefix(content, "gitdir:"))
			if !filepath.IsAbs(target) {
				target = filepath.Join(current, target)
			}
			return current, filepath.Clean(target)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", ""
		}
		current = parent
	}
}

func gitCommonDir(gitDir string) string {
	if pointer, ok := readSmallFile(filepath.Join(gitDir, "commondir")); ok {
		if pointer = strings.TrimSpace(pointer); pointer != "" {
			if !filepath.IsAbs(pointer) {
				pointer = filepath.Join(gitDir, pointer)
			}
			return filepath.Clean(pointer)
		}
	}
	return gitDir
}

func resolveGitRef(gitDir, commonDir, ref string) string {
	for _, part := range strings.Split(ref, "/") {
		if part == ".." {
			return ""
		}
	}
	for _, base := range []string{gitDir, commonDir} {
		if value, ok := readSmallFile(filepath.Join(base, filepath.FromSlash(ref))); ok {
			return validCommitSHA(value)
		}
	}
	packed, _ := readSmallFile(filepath.Join(commonDir, "packed-refs"))
	for _, line := range strings.Split(packed, "\n") {
		sha, name, found := strings.Cut(line, " ")
		if found && strings.TrimSpace(name) == ref {
			return validCommitSHA(sha)
		}
	}
	return ""
}

func gitOriginURL(commonDir string) string {
	config, _ := readSmallFile(filepath.Join(commonDir, "config"))
	inOrigin := false
	for _, raw := range strings.Split(config, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "[") {
			inOrigin = strings.Join(strings.Fields(line), " ") == `[remote "origin"]`
			continue
		}
		if key, value, found := strings.Cut(line, "="); inOrigin && found && strings.EqualFold(strings.TrimSpace(key), "url") {
			return normalizeRepositoryURL(strings.TrimSpace(value))
		}
	}
	return ""
}

// readLocalGit reads HEAD, branch and origin from .git files; no git binary needed.
func readLocalGit(start string) vcsInfo {
	root, gitDir := findGitDir(start)
	if gitDir == "" {
		return vcsInfo{}
	}
	commonDir := gitCommonDir(gitDir)
	head, _ := readSmallFile(filepath.Join(gitDir, "HEAD"))
	head = strings.TrimSpace(head)
	info := vcsInfo{source: "git", root: root, repository: gitOriginURL(commonDir)}
	if ref, ok := strings.CutPrefix(head, "ref:"); ok {
		ref = strings.TrimSpace(ref)
		info.revision = resolveGitRef(gitDir, commonDir, ref)
		info.branch = stripHeads(ref)
	} else {
		info.revision = validCommitSHA(head)
	}
	if info.revision == "" {
		return vcsInfo{}
	}
	return info
}

type vcsSources struct {
	env       vcsEnv
	cwd       string
	buildInfo func() (*debug.BuildInfo, bool)
}

func defaultVCSSources() vcsSources {
	cwd, _ := os.Getwd()
	return vcsSources{env: os.Getenv, cwd: cwd, buildInfo: debug.ReadBuildInfo}
}

func detectVCS(ctx context.Context, release string, sources vcsSources) vcsInfo {
	if sha := validCommitSHA(release); sha != "" {
		return withLocalDetails(vcsInfo{revision: sha, source: "release"}, sources)
	}
	switch strings.ToLower(strings.TrimSpace(sources.env("NEATLOGS_VCS_DETECT"))) {
	case "0", "false", "no":
		return vcsInfo{}
	}
	for _, detect := range []func() vcsInfo{
		func() vcsInfo { return vcsFromOTelResource(ctx) },
		func() vcsInfo { return vcsFromPlatform(sources.env) },
		func() vcsInfo { return vcsFromBuildInfo(sources.buildInfo) },
	} {
		if found := detect(); found.revision != "" {
			return withLocalDetails(found, sources)
		}
	}
	local := readLocalGit(sources.cwd)
	if local.revision != "" {
		startVCSDirtyCheck(local.root, local.revision)
	}
	return local
}

// withLocalDetails fills branch and repository from a local checkout that is
// at the same commit; another checkout's details would describe other code.
func withLocalDetails(found vcsInfo, sources vcsSources) vcsInfo {
	switch strings.ToLower(strings.TrimSpace(sources.env("NEATLOGS_VCS_DETECT"))) {
	case "0", "false", "no":
		return found
	}
	local := readLocalGit(sources.cwd)
	if local.revision != found.revision {
		return found
	}
	if found.branch == "" {
		found.branch = local.branch
	}
	if found.repository == "" {
		found.repository = local.repository
	}
	if found.dirty == nil {
		startVCSDirtyCheck(local.root, local.revision)
	}
	return found
}

func gitCommandEnv() []string {
	env := []string{"GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0"}
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			env = append(env, entry)
		}
	}
	return env
}

func startVCSDirtyCheck(root, sha string) {
	key := root + "\x00" + sha
	vcsDirtyMu.Lock()
	if _, started := vcsDirtyChecks[key]; started {
		vcsDirtyMu.Unlock()
		return
	}
	vcsDirtyChecks[key] = nil
	vcsDirtyMu.Unlock()

	go func() {
		git, err := exec.LookPath("git")
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), vcsDirtyTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, git, "-C", root, "status", "--porcelain=v2", "--branch", "--untracked-files=no")
		cmd.Env = gitCommandEnv()
		output, err := cmd.Output()
		if err != nil || len(output) > vcsMaxFileBytes {
			return
		}
		lines := strings.Split(string(output), "\n")
		headMatches, dirty := false, false
		for _, line := range lines {
			if line == "# branch.oid "+sha {
				headMatches = true
			} else if line != "" && !strings.HasPrefix(line, "#") {
				dirty = true
			}
		}
		if !headMatches {
			return
		}
		vcsDirtyMu.Lock()
		vcsDirtyChecks[key] = &dirty
		vcsDirtyMu.Unlock()
	}()
}

// vcsDirtyFor reports whether the work tree at sha had uncommitted changes.
func vcsDirtyFor(sha string) (bool, bool) {
	if sha == "" {
		return false, false
	}
	vcsDirtyMu.Lock()
	defer vcsDirtyMu.Unlock()
	for key, value := range vcsDirtyChecks {
		if value != nil && strings.HasSuffix(key, "\x00"+sha) {
			return *value, true
		}
	}
	return false, false
}

// releaseAttributes returns the release label and the running commit.
func releaseAttributes(ctx context.Context, release string) []attribute.KeyValue {
	release = strings.TrimSpace(release)
	if release == "" {
		release = strings.TrimSpace(os.Getenv("NEATLOGS_RELEASE"))
	}
	var attrs []attribute.KeyValue
	if release != "" && len(release) <= vcsMaxTextLength {
		attrs = append(attrs, attribute.String(releaseKey, release))
	}
	return append(attrs, detectVCS(ctx, release, defaultVCSSources()).attributes()...)
}
