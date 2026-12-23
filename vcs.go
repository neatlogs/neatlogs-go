package neatlogs

import (
	"bytes"
	"context"
	"encoding/binary"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
)

// Which commit of the application's own repository this process is running.
// Sources, first match wins: an explicit Release that is a full commit SHA
// (Config.Release / NEATLOGS_RELEASE), vcs.* attributes the application set in
// OTEL_RESOURCE_ATTRIBUTES, the VCS stamp Go writes into the binary, then a
// hosting platform's commit variable (trusted only when that platform's own
// marker variable is set). Nothing is sent when none applies: a checkout in the
// working directory or a CI job's variables do not say what the binary was
// built from. They only add the branch and repository of the same commit.
const (
	vcsRevisionKey   = "vcs.ref.head.revision"
	vcsBranchKey     = "vcs.ref.head.name"
	vcsRepositoryKey = "vcs.repository.url.full"
	vcsDirtyKey      = "neatlogs.vcs.dirty"
	vcsSourceKey     = "neatlogs.vcs.source"
	releaseKey       = "neatlogs.provenance.release"

	// The name OpenTelemetry used before vcs.ref.head.revision.
	vcsDeprecatedRevisionKey = "vcs.repository.ref.revision"

	vcsMaxFileBytes  = 1 << 20
	vcsMaxTextLength = 1024
	vcsGitTimeout    = 2 * time.Second
)

var (
	commitSHAPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	scpRemotePattern = regexp.MustCompile(`^(?:[^@/\s]+@)?([A-Za-z0-9.-]+):([^/\s][^\s]*)$`)
)

type vcsInfo struct {
	revision, branch, repository, source string
	dirty                                bool
}

func (v vcsInfo) attributes() []attribute.KeyValue {
	var attrs []attribute.KeyValue
	if v.revision != "" {
		attrs = append(attrs,
			attribute.String(vcsRevisionKey, v.revision),
			attribute.String(vcsSourceKey, v.source),
		)
	}
	if v.branch != "" {
		attrs = append(attrs, attribute.String(vcsBranchKey, v.branch))
	}
	if v.repository != "" {
		attrs = append(attrs, attribute.String(vcsRepositoryKey, v.repository))
	}
	if v.dirty {
		attrs = append(attrs, attribute.Bool(vcsDirtyKey, true))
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

type vcsPlatform struct {
	source     string
	ci         bool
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
		source: "github_actions", ci: true, markers: []string{"GITHUB_ACTIONS"},
		// On pull requests this is the merge commit, which is what CI checks out.
		commit: envVar("GITHUB_SHA"), branch: envVar("GITHUB_REF_NAME"),
		repository: func(env vcsEnv) string {
			return joinRepositoryURL(env("GITHUB_SERVER_URL"), env("GITHUB_REPOSITORY"))
		},
	},
	// CI_REPOSITORY_URL embeds the job token; CI_PROJECT_URL does not.
	{
		source: "gitlab_ci", ci: true, markers: []string{"GITLAB_CI"},
		commit: envVar("CI_COMMIT_SHA"), branch: envVar("CI_COMMIT_REF_NAME"), repository: envRepository("CI_PROJECT_URL"),
	},
	{
		source: "circleci", ci: true, markers: []string{"CIRCLECI"},
		commit: envVar("CIRCLE_SHA1"), branch: envVar("CIRCLE_BRANCH"), repository: envRepository("CIRCLE_REPOSITORY_URL"),
	},
	{
		source: "buildkite", ci: true, markers: []string{"BUILDKITE"},
		commit: envVar("BUILDKITE_COMMIT"), branch: envVar("BUILDKITE_BRANCH"), repository: envRepository("BUILDKITE_REPO"),
	},
	{
		source: "aws_codebuild", ci: true, markers: []string{"CODEBUILD_BUILD_ID"},
		commit:     envVar("CODEBUILD_RESOLVED_SOURCE_VERSION"),
		branch:     func(env vcsEnv) string { return stripHeads(env("CODEBUILD_WEBHOOK_HEAD_REF")) },
		repository: envRepository("CODEBUILD_SOURCE_REPO_URL"),
	},
	{
		source: "bitbucket_pipelines", ci: true, markers: []string{"BITBUCKET_BUILD_NUMBER"},
		commit: envVar("BITBUCKET_COMMIT"), branch: envVar("BITBUCKET_BRANCH"), repository: envRepository("BITBUCKET_GIT_HTTP_ORIGIN"),
	},
	{
		source: "azure_pipelines", ci: true, markers: []string{"TF_BUILD"},
		commit: envVar("BUILD_SOURCEVERSION"), branch: envVar("BUILD_SOURCEBRANCHNAME"), repository: envRepository("BUILD_REPOSITORY_URI"),
	},
}

// vcsFromPlatform also reports whether the variables describe a CI job.
func vcsFromPlatform(env vcsEnv) (vcsInfo, bool) {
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
		return info, platform.ci
	}
	return vcsInfo{}, false
}

// vcsDeclared reads the vcs.* attributes the application set itself.
func vcsDeclared(attrs []attribute.KeyValue) vcsInfo {
	values := map[string]string{}
	for _, kv := range attrs {
		values[string(kv.Key)] = kv.Value.Emit()
	}
	declared := vcsInfo{
		revision:   vcsText(values[vcsRevisionKey]),
		branch:     vcsText(values[vcsBranchKey]),
		repository: normalizeRepositoryURL(values[vcsRepositoryKey]),
	}
	if declared.revision == "" {
		declared.revision = vcsText(values[vcsDeprecatedRevisionKey])
	}
	return declared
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
	return vcsInfo{revision: sha, source: "go_buildinfo", dirty: settings["vcs.modified"] == "true"}
}

// findGitDir returns the work tree root and git dir of the repository holding start.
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

// filesInCommit returns which paths the commit itself holds; the index may list
// others. None when git is missing, slow or refuses.
func filesInCommit(ctx context.Context, root, revision string, paths []string) map[string]bool {
	ctx, cancel := context.WithTimeout(ctx, vcsGitTimeout)
	defer cancel()
	args := append([]string{"-C", root, "ls-tree", "--full-tree", "--name-only", "-z", revision, "--"}, paths...)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = []string{"GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1"}
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	output, err := cmd.Output()
	if err != nil {
		return nil
	}
	held := map[string]bool{}
	for _, file := range strings.Split(string(output), "\x00") {
		held[file] = true
	}
	return held
}

// isTrackedByGit reports whether the index lists name (index formats 2 and 3).
func isTrackedByGit(gitDir, name string) bool {
	index, err := os.ReadFile(filepath.Join(gitDir, "index"))
	if err != nil || len(index) < 12 || string(index[:4]) != "DIRC" {
		return false
	}
	if version := binary.BigEndian.Uint32(index[4:]); version != 2 && version != 3 {
		return false
	}
	entry := append([]byte(name), 0)
	length := uint16(min(len(name), 0xfff))
	for start := 12; ; start++ {
		offset := bytes.Index(index[start:], entry)
		if offset < 0 {
			return false
		}
		start += offset
		// The 16-bit flags before a name end with its length; format 3 may add 16 more.
		for _, back := range []int{2, 4} {
			if binary.BigEndian.Uint16(index[start-back:])&0xfff == length {
				return true
			}
		}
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
	_, gitDir := findGitDir(start)
	if gitDir == "" {
		return vcsInfo{}
	}
	commonDir := gitCommonDir(gitDir)
	head, _ := readSmallFile(filepath.Join(gitDir, "HEAD"))
	head = strings.TrimSpace(head)
	info := vcsInfo{source: "git", repository: gitOriginURL(commonDir)}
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

func vcsDetectionEnabled(env vcsEnv) bool {
	switch strings.ToLower(strings.TrimSpace(env("NEATLOGS_VCS_DETECT"))) {
	case "0", "false", "no":
		return false
	}
	return true
}

func detectVCS(release string, declared vcsInfo, sources vcsSources) vcsInfo {
	var buildInfo, local, platform vcsInfo
	var ci bool
	if vcsDetectionEnabled(sources.env) {
		buildInfo = vcsFromBuildInfo(sources.buildInfo)
		local = readLocalGit(sources.cwd)
		platform, ci = vcsFromPlatform(sources.env)
	}
	details := vcsInfo{branch: declared.branch, repository: declared.repository}
	declared.revision = validCommitSHA(declared.revision)
	host := platform
	if ci {
		host = vcsInfo{}
	}

	var found vcsInfo
	for _, candidate := range []vcsInfo{
		{revision: validCommitSHA(release), source: "release"},
		{revision: declared.revision, source: "otel"},
		buildInfo, host,
	} {
		if candidate.revision != "" {
			found = candidate
			break
		}
	}
	if found.revision == "" {
		return details
	}

	if buildInfo.revision == found.revision {
		found.dirty = buildInfo.dirty
	}
	for _, donor := range []vcsInfo{declared, local, platform} {
		if donor.revision == found.revision {
			found = found.completedBy(donor)
		}
	}
	return found
}

func (v vcsInfo) completedBy(donor vcsInfo) vcsInfo {
	if v.branch == "" {
		v.branch = donor.branch
	}
	if v.repository == "" {
		v.repository = donor.repository
	}
	return v
}

// resolvedRelease is Config.Release, else NEATLOGS_RELEASE.
func resolvedRelease(cfg Config) string {
	if release := vcsText(cfg.Release); release != "" {
		return release
	}
	return vcsText(os.Getenv("NEATLOGS_RELEASE"))
}

// withVCS returns the resource naming one commit and its own repository,
// without credentials in the repository URL.
func withVCS(base *resource.Resource, release string, sources vcsSources) *resource.Resource {
	found := detectVCS(release, vcsDeclared(base.Attributes()), sources)
	attrs := make([]attribute.KeyValue, 0, base.Len()+6)
	for _, kv := range base.Attributes() {
		switch kv.Key {
		case vcsRepositoryKey:
			continue
		case vcsRevisionKey, vcsDeprecatedRevisionKey, vcsBranchKey, vcsSourceKey, vcsDirtyKey:
			if found.revision != "" {
				continue
			}
		}
		attrs = append(attrs, kv)
	}
	if release != "" {
		attrs = append(attrs, attribute.String(releaseKey, release))
	}
	return resource.NewWithAttributes(base.SchemaURL(), append(attrs, found.attributes()...)...)
}
