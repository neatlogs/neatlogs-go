package neatlogs

import (
	"context"
	"runtime/debug"
	"testing"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Every span carries the SDK version as `neatlogs.sdk.version` (parity with the
// Python and TypeScript SDKs) and on its instrumentation scope. service.version
// belongs to the application, so the SDK leaves it to OTEL_RESOURCE_ATTRIBUTES.
func TestVersion_StampedOnResourceAndScope(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.version=app-release-7")
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	sd, err := Init(ctx, Config{WorkflowName: "wf-test"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer sd(ctx)

	_, _, end := Trace(ctx, "root")
	end()

	Flush(ctx)

	spans := sink.GetSpans()
	if len(spans) == 0 {
		t.Fatal("no spans exported")
	}
	for _, s := range spans {
		resource := map[string]string{}
		for _, kv := range s.Resource.Attributes() {
			resource[string(kv.Key)] = kv.Value.Emit()
		}
		if got := resource["neatlogs.sdk.version"]; got != Version {
			t.Errorf("span %q: neatlogs.sdk.version = %q, want %q", s.Name, got, Version)
		}
		if got := resource["service.version"]; got != "app-release-7" {
			t.Errorf("span %q: service.version = %q, want the application's own", s.Name, got)
		}
		if s.InstrumentationScope.Version != Version {
			t.Errorf("span %q: scope version = %q, want %q", s.Name, s.InstrumentationScope.Version, Version)
		}
	}
}

func TestModuleVersion(t *testing.T) {
	sdk := func(version string, replace *debug.Module) *debug.Module {
		return &debug.Module{Path: sdkModulePath, Version: version, Replace: replace}
	}
	cases := []struct {
		name string
		info *debug.BuildInfo
		want string
	}{
		{"dependency at a release tag", &debug.BuildInfo{Main: debug.Module{Path: "example.com/app"}, Deps: []*debug.Module{{Path: "example.com/other", Version: "v2.0.0"}, sdk("v0.1.17", nil)}}, "0.1.17"},
		{"dependency at a pseudo-version", &debug.BuildInfo{Deps: []*debug.Module{sdk("v0.1.18-0.20261221120000-abcdef123456", nil)}}, "0.1.18-0.20261221120000-abcdef123456"},
		{"this module's own command", &debug.BuildInfo{Main: *sdk("v0.1.17", nil)}, "0.1.17"},
		{"replaced by a local directory", &debug.BuildInfo{Deps: []*debug.Module{sdk("v0.1.17", &debug.Module{Path: "../neatlogs-go"})}}, "devel"},
		{"replaced by another published version", &debug.BuildInfo{Deps: []*debug.Module{sdk("v0.1.17", &debug.Module{Path: "example.com/fork", Version: "v0.1.17-fix.1"})}}, "0.1.17-fix.1"},
		{"untagged source build", &debug.BuildInfo{Main: *sdk("(devel)", nil)}, "devel"},
		{"not a dependency", &debug.BuildInfo{Main: debug.Module{Path: "example.com/app"}}, "devel"},
	}
	for _, c := range cases {
		info := c.info
		if got := moduleVersion(func() (*debug.BuildInfo, bool) { return info, true }); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
	if got := moduleVersion(func() (*debug.BuildInfo, bool) { return nil, false }); got != "devel" {
		t.Errorf("no build information: got %q, want devel", got)
	}
}
