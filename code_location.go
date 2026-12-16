package neatlogs

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

var (
	codeLocationHome, _ = os.UserHomeDir()
	goRootSource        = filepath.Join(runtime.GOROOT(), "src") + string(filepath.Separator)
)

const (
	sdkModulePath         = "github.com/neatlogs/neatlogs-go"
	maxCallSiteFrames     = 64
	codeLocationEnvToggle = "NEATLOGS_CAPTURE_CODE_LOCATION"
)

func manualSpanCodeLocation() []attribute.KeyValue {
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

func frameCodeLocation(frame runtime.Frame) []attribute.KeyValue {
	if frame.File == "" || frame.Line <= 0 {
		return nil
	}
	file := frame.File
	if codeLocationHome != "" {
		if rel, err := filepath.Rel(codeLocationHome, file); err == nil && filepath.IsLocal(rel) {
			file = rel
		}
	}
	location := []attribute.KeyValue{
		attribute.String("neatlogs.code.file.path", filepath.ToSlash(file)),
		attribute.Int("neatlogs.code.line.number", frame.Line),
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

// codeProvenanceProcessor records where application code started each
// auto-captured span, and whether the running checkout had uncommitted changes.
type codeProvenanceProcessor struct {
	captureCallSite bool
}

func newCodeProvenanceProcessor() *codeProvenanceProcessor {
	return &codeProvenanceProcessor{captureCallSite: codeLocationCaptureEnabled()}
}

func (p *codeProvenanceProcessor) OnStart(_ context.Context, s sdktrace.ReadWriteSpan) {
	if s.Name() == completionMarkerName {
		return
	}
	if !s.Parent().IsValid() {
		applyVCSDirty(s)
	}
	if !p.captureCallSite {
		return
	}
	for _, kv := range s.Attributes() {
		switch kv.Key {
		case "neatlogs.code.file.path", "code.file.path", "code.filepath":
			return
		}
	}
	if site := applicationCallSite(); len(site) > 0 {
		s.SetAttributes(site...)
	}
}

func applyVCSDirty(s sdktrace.ReadWriteSpan) {
	resource := s.Resource()
	if resource == nil {
		return
	}
	for _, kv := range resource.Attributes() {
		if kv.Key == vcsDirtyKey {
			return
		}
	}
	for _, kv := range resource.Attributes() {
		if kv.Key == vcsRevisionKey {
			if dirty, ok := vcsDirtyFor(kv.Value.AsString()); ok {
				s.SetAttributes(attribute.Bool(vcsDirtyKey, dirty))
			}
			return
		}
	}
}

func (p *codeProvenanceProcessor) OnEnd(sdktrace.ReadOnlySpan)      {}
func (p *codeProvenanceProcessor) Shutdown(context.Context) error   { return nil }
func (p *codeProvenanceProcessor) ForceFlush(context.Context) error { return nil }
