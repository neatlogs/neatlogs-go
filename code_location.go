package neatlogs

import (
	"context"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

var (
	goRootSource = filepath.Join(runtime.GOROOT(), "src") + string(filepath.Separator)
	sourceFiles  sync.Map // runtime.Frame.File to sourceFile
	checkouts    sync.Map // commit to a folder where it is checked out
	committed    sync.Map // sourceFile to whether the commit holds it
	buildInfo    = sync.OnceValue(func() *debug.BuildInfo {
		info, _ := debug.ReadBuildInfo()
		return info
	})
)

const (
	codeFilePathKey = "neatlogs.code.file.path"
	// The commit that holds the file at that path. Absent when not known.
	codeFileRevisionKey = "neatlogs.code.file.revision"

	sdkModulePath         = "github.com/neatlogs/neatlogs-go"
	maxCallSiteFrames     = 64
	codeLocationEnvToggle = "NEATLOGS_CAPTURE_CODE_LOCATION"
)

func manualSpanCodeLocation() []attribute.KeyValue {
	if !codeLocationCaptureEnabled() {
		return nil
	}
	var pcs [1]uintptr
	// Skip runtime.Callers, this helper, startTypedSpan, and Trace or StartSpan.
	if runtime.Callers(4, pcs[:]) == 0 {
		return nil
	}
	frame, _ := runtime.CallersFrames(pcs[:]).Next()
	return frameCodeLocation(frame)
}

// splitFunction separates "pkg/path.Type.Method" into package and symbol.
func splitFunction(function string) (string, string) {
	start := strings.LastIndexByte(function, '/') + 1
	offset := strings.IndexByte(function[start:], '.')
	if offset < 0 {
		return "", function
	}
	index := start + offset
	return function[:index], function[index+1:]
}

type sourceFile struct{ path, revision string }

// locateSourceFile returns where a frame's file is in its repository, never its
// absolute path. Without a repository the path starts at the module's folder,
// and nothing confirms it.
func locateSourceFile(frame runtime.Frame) sourceFile {
	if known, ok := sourceFiles.Load(frame.File); ok {
		return known.(sourceFile)
	}
	file := repositoryFile(frame.File)
	if file.path == "" {
		pkg, _ := splitFunction(frame.Function)
		file.path = moduleFile(pkg, path.Base(filepath.ToSlash(frame.File)), buildInfo())
	}
	sourceFiles.Store(frame.File, file)
	return file
}

func repositoryFile(file string) sourceFile {
	if !filepath.IsAbs(file) || !vcsDetectionEnabled(os.Getenv) {
		return sourceFile{}
	}
	resolved, err := filepath.EvalSymlinks(file)
	if err != nil {
		return sourceFile{} // built on another machine
	}
	root, gitDir := findGitDir(filepath.Dir(resolved))
	if gitDir == "" {
		return sourceFile{}
	}
	relative, err := filepath.Rel(root, resolved)
	if err != nil {
		return sourceFile{}
	}
	found := sourceFile{path: filepath.ToSlash(relative)}
	if isTrackedByGit(gitDir, found.path) {
		found.revision = readLocalGit(root).revision
		checkouts.LoadOrStore(found.revision, root)
	}
	return found
}

// moduleFile places a file of package pkg inside the module that holds it.
func moduleFile(pkg, name string, info *debug.BuildInfo) string {
	if unescaped, err := url.PathUnescape(pkg); err == nil {
		pkg = unescaped
	}
	if info == nil {
		info = &debug.BuildInfo{}
	}
	if pkg == "main" {
		pkg = info.Path
		if pkg == "" || pkg == "command-line-arguments" {
			return name
		}
	}
	module := ""
	for _, candidate := range append([]*debug.Module{&info.Main}, info.Deps...) {
		inside := pkg == candidate.Path || strings.HasPrefix(pkg, candidate.Path+"/")
		if candidate.Path != "" && inside && len(candidate.Path) > len(module) {
			module = candidate.Path
		}
	}
	return path.Join(strings.TrimPrefix(strings.TrimPrefix(pkg, module), "/"), name)
}

// confirmSourceFiles keeps a file's revision only when it is the exported commit
// and holds the file.
func confirmSourceFiles(ctx context.Context, stubs []spanStub) {
	claims := make([]sourceFile, len(stubs))
	unknown := map[string][]string{}
	for index, stub := range stubs {
		claim := sourceFile{path: attributeText(stub.Attributes, codeFilePathKey), revision: attributeText(stub.Attributes, codeFileRevisionKey)}
		if claim.path == "" || claim.revision == "" || claim.revision != attributeText(stub.Resource.Attributes(), vcsRevisionKey) {
			continue
		}
		claims[index] = claim
		if _, known := committed.Load(claim); !known && !slices.Contains(unknown[claim.revision], claim.path) {
			unknown[claim.revision] = append(unknown[claim.revision], claim.path)
		}
	}
	for revision, paths := range unknown {
		var held map[string]bool
		if root, ok := checkouts.Load(revision); ok {
			held = filesInCommit(ctx, root.(string), revision, paths)
		}
		for _, file := range paths {
			committed.Store(sourceFile{path: file, revision: revision}, held[file])
		}
	}
	for index := range stubs {
		if held, _ := committed.Load(claims[index]); held != true {
			stubs[index].Attributes = withoutAttribute(stubs[index].Attributes, codeFileRevisionKey)
		}
	}
}

func attributeText(attrs []attribute.KeyValue, key attribute.Key) string {
	for _, kv := range attrs {
		if kv.Key == key {
			return kv.Value.AsString()
		}
	}
	return ""
}

func withoutAttribute(attrs []attribute.KeyValue, key attribute.Key) []attribute.KeyValue {
	return slices.DeleteFunc(slices.Clone(attrs), func(kv attribute.KeyValue) bool { return kv.Key == key })
}

// exportableResource cleans a resource the same way as a span. A file's revision
// only means something next to a span's path.
func exportableResource(base *resource.Resource) *resource.Resource {
	attrs := withoutAttribute(exportableAttributes(base.Attributes()), codeFileRevisionKey)
	if slices.Equal(attrs, base.Attributes()) {
		return base
	}
	return resource.NewWithAttributes(base.SchemaURL(), attrs...)
}

// exportableAttributes cleans the repository URL and source paths on a span or
// resource, whoever set them.
func exportableAttributes(attrs []attribute.KeyValue) []attribute.KeyValue {
	cleaned := make([]attribute.KeyValue, 0, len(attrs))
	for _, kv := range attrs {
		switch kv.Key {
		case vcsRepositoryKey:
			repository := normalizeRepositoryURL(kv.Value.Emit())
			if repository == "" {
				continue
			}
			kv.Value = attribute.StringValue(repository)
		case codeFilePathKey, "code.file.path", "code.filepath":
			file := exportableSourcePath(kv.Value.Emit())
			if file == "" {
				continue
			}
			kv.Value = attribute.StringValue(file)
		}
		cleaned = append(cleaned, kv)
	}
	return cleaned
}

func exportableSourcePath(file string) string {
	slashed := strings.ReplaceAll(file, `\`, "/")
	if filepath.IsAbs(file) {
		if found := repositoryFile(file); found.path != "" {
			return found.path
		}
		return path.Base(slashed)
	}
	drive := len(slashed) > 1 && slashed[1] == ':'
	if drive || strings.HasPrefix(slashed, "/") || strings.HasPrefix(slashed, "~") || strings.HasPrefix(slashed, "file:") {
		return ""
	}
	for _, part := range strings.Split(slashed, "/") {
		if part == ".." {
			return ""
		}
	}
	return slashed
}

func frameCodeLocation(frame runtime.Frame) []attribute.KeyValue {
	if frame.File == "" || frame.Line <= 0 {
		return nil
	}
	file := locateSourceFile(frame)
	location := []attribute.KeyValue{
		attribute.String(codeFilePathKey, file.path),
		attribute.Int("neatlogs.code.line.number", frame.Line),
	}
	if file.revision != "" {
		location = append(location, attribute.String(codeFileRevisionKey, file.revision))
	}
	if pkg, symbol := splitFunction(frame.Function); pkg != "" {
		location = append(location,
			attribute.String("neatlogs.code.function.name", symbol),
			attribute.String("neatlogs.code.namespace", pkg),
		)
	}
	return location
}

// isApplicationFrame reports whether a frame belongs to the application rather
// than the Go runtime, the standard library, this SDK or a dependency.
func isApplicationFrame(frame runtime.Frame) bool {
	pkg, _ := splitFunction(frame.Function)
	if pkg == "" || frame.File == "" {
		return false
	}
	if pkg == sdkModulePath || strings.HasPrefix(pkg, sdkModulePath+"/") ||
		strings.HasPrefix(pkg, "go.opentelemetry.io/") {
		return false
	}
	file := filepath.ToSlash(frame.File)
	if strings.Contains(file, "/pkg/mod/") || strings.Contains(file, "/vendor/") || strings.Contains(file, "@v") {
		return false
	}
	if filepath.IsAbs(frame.File) {
		return !strings.HasPrefix(frame.File, goRootSource)
	}
	// -trimpath builds: standard library packages have no dot in their first element.
	first, _, _ := strings.Cut(pkg, "/")
	return pkg == "main" || strings.Contains(first, ".")
}

// applicationCallSite returns the neatlogs.code.* attributes of the nearest
// application frame on the current goroutine's stack.
func applicationCallSite() []attribute.KeyValue {
	var pcs [maxCallSiteFrames]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		frame, more := frames.Next()
		if isApplicationFrame(frame) {
			return frameCodeLocation(frame)
		}
		if !more {
			return nil
		}
	}
}

func codeLocationCaptureEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(codeLocationEnvToggle))) {
	case "0", "false", "no":
		return false
	}
	return true
}

type manualCodeLocationKey struct{}

type manualCodeLocationValue struct {
	attrs []attribute.KeyValue
}

type manualCodeLocationContext struct {
	context.Context
	attrs []attribute.KeyValue
}

func (c *manualCodeLocationContext) Value(key any) any {
	if key == (manualCodeLocationKey{}) {
		return manualCodeLocationValue{attrs: c.attrs}
	}
	return c.Context.Value(key)
}

func withManualCodeLocation(ctx context.Context, attrs []attribute.KeyValue) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return &manualCodeLocationContext{Context: ctx, attrs: attrs}
}

func withoutManualCodeLocation(ctx context.Context) context.Context {
	if wrapped, ok := ctx.(*manualCodeLocationContext); ok {
		return wrapped.Context
	}
	return ctx
}

func manualCodeLocationFromContext(ctx context.Context) ([]attribute.KeyValue, bool) {
	if ctx == nil {
		return nil, false
	}
	value, ok := ctx.Value(manualCodeLocationKey{}).(manualCodeLocationValue)
	return value.attrs, ok
}

// codeProvenanceProcessor records where application code started each
// auto-captured or manual span. Registered after identityProcessor so
// Identify(ctx) root attributes claim span attribute slots ahead of inferred
// code-location fields.
type codeProvenanceProcessor struct {
	captureCallSite bool
}

func newCodeProvenanceProcessor() *codeProvenanceProcessor {
	return &codeProvenanceProcessor{captureCallSite: codeLocationCaptureEnabled()}
}

func (p *codeProvenanceProcessor) OnStart(parent context.Context, s sdktrace.ReadWriteSpan) {
	if s == nil || !p.captureCallSite || s.Name() == completionMarkerName {
		return
	}
	if inferred, ok := manualCodeLocationFromContext(parent); ok {
		if len(inferred) > 0 {
			s.SetAttributes(inferred...)
		}
		return
	}
	for _, kv := range s.Attributes() {
		switch kv.Key {
		case codeFilePathKey, "code.file.path", "code.filepath":
			return
		}
	}
	if site := applicationCallSite(); len(site) > 0 {
		s.SetAttributes(site...)
	}
}

func (p *codeProvenanceProcessor) OnEnd(sdktrace.ReadOnlySpan)      {}
func (p *codeProvenanceProcessor) Shutdown(context.Context) error   { return nil }
func (p *codeProvenanceProcessor) ForceFlush(context.Context) error { return nil }
