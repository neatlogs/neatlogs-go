package neatlogs_test

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/neatlogs/neatlogs-go"
)

func providerSpanAttributes(t *testing.T) (map[string]any, int) {
	t.Helper()
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	shutdown, err := neatlogs.Init(ctx, neatlogs.Config{WorkflowName: "callsite"}, neatlogs.WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(ctx)

	_, _, line, _ := runtime.Caller(0)
	_, _, end := neatlogs.StartProviderSpan(ctx, "generate_content", "llm")
	end()
	neatlogs.Flush(ctx)

	for _, span := range sink.GetSpans() {
		if span.Name != "generate_content" {
			continue
		}
		attrs := map[string]any{}
		for _, kv := range span.Attributes {
			attrs[string(kv.Key)] = kv.Value.AsInterface()
		}
		return attrs, line + 1
	}
	t.Fatal("provider span not exported")
	return nil, 0
}

func TestProviderSpanRecordsTheApplicationCallSite(t *testing.T) {
	attrs, line := providerSpanAttributes(t)
	if got := attrs["neatlogs.code.file.path"]; got == nil || filepath.Base(got.(string)) != "callsite_test.go" {
		t.Fatalf("neatlogs.code.file.path = %v", got)
	}
	if got := attrs["neatlogs.code.line.number"]; got != int64(line) {
		t.Fatalf("neatlogs.code.line.number = %v, want %d", got, line)
	}
}

func TestProviderSpanCallSiteCanBeTurnedOff(t *testing.T) {
	t.Setenv("NEATLOGS_CAPTURE_CODE_LOCATION", "false")
	attrs, _ := providerSpanAttributes(t)
	if got, ok := attrs["neatlogs.code.file.path"]; ok {
		t.Fatalf("captured %v while disabled", got)
	}
}

func TestTurningCaptureOffCoversTrace(t *testing.T) {
	t.Setenv("NEATLOGS_CAPTURE_CODE_LOCATION", "false")
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	shutdown, err := neatlogs.Init(ctx, neatlogs.Config{WorkflowName: "callsite"}, neatlogs.WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(ctx)
	_, _, end := neatlogs.Trace(ctx, "inline")
	end()
	neatlogs.Flush(ctx)
	for _, span := range sink.GetSpans() {
		for _, kv := range span.Attributes {
			if strings.Contains(string(kv.Key), "code.") {
				t.Fatalf("span %q recorded %s while disabled", span.Name, kv.Key)
			}
		}
	}
}

func TestProviderSpanUnderManualTraceRecordsOwnCallSite(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	client, err := neatlogs.NewClient(ctx, neatlogs.Config{WorkflowName: "callsite"}, neatlogs.WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown(ctx)

	ctx = client.Context(ctx)
	_, _, rootLine, _ := runtime.Caller(0)
	rootCtx, _, endRoot := neatlogs.Trace(ctx, "manual_root")
	_, _, providerLine, _ := runtime.Caller(0)
	_, _, endProvider := neatlogs.StartProviderSpan(rootCtx, "generate_content", "llm")
	endProvider()
	endRoot()
	if err := client.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	gotLines := map[string]int64{}
	for _, span := range sink.GetSpans() {
		for _, kv := range span.Attributes {
			if string(kv.Key) == "neatlogs.code.line.number" {
				gotLines[span.Name] = kv.Value.AsInt64()
			}
		}
	}
	if got := gotLines["manual_root"]; got != int64(rootLine+1) {
		t.Fatalf("manual_root neatlogs.code.line.number = %d, want %d", got, rootLine+1)
	}
	if got := gotLines["generate_content"]; got != int64(providerLine+1) {
		t.Fatalf("generate_content neatlogs.code.line.number = %d, want %d", got, providerLine+1)
	}
}
