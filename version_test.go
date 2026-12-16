package neatlogs

import (
	"context"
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
