package neatlogs

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	attrs "github.com/neatlogs/neatlogs-go/internal/attributes"
)

// A bare provider span (kind=llm) with no surrounding span must get a synthetic
// WORKFLOW root, otherwise the backend finalizer drops the trace.
func TestAutoRoot_WrapsBareLLMSpan(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	sd, err := Init(ctx, Config{WorkflowName: "wf-test"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer sd(ctx)

	_, span, end := StartProviderSpan(ctx, "google_genai.models.generate_content", attrs.KindLLM)
	span.SetAttributes(attribute.String(attrs.SpanKind, attrs.KindLLM))
	end()

	Flush(ctx)

	var sawWorkflowRoot, sawLLM bool
	var llmHasParent bool
	for _, s := range sink.GetSpans() {
		kind := spanKindOf(s.Attributes)
		switch kind {
		case attrs.KindWorkflow:
			if !s.Parent.IsValid() {
				sawWorkflowRoot = true
			}
		case attrs.KindLLM:
			sawLLM = true
			llmHasParent = s.Parent.IsValid()
		}
	}
	if !sawWorkflowRoot {
		t.Error("expected a parentless workflow root span")
	}
	if !sawLLM || !llmHasParent {
		t.Error("expected the llm span to be nested under the workflow root")
	}
}

// When the caller already has a recording span active, auto-root must NOT fire
// (the existing span anchors the trace); double-rooting would distort it.
func TestAutoRoot_SkipsWhenParentRecording(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	sd, err := Init(ctx, Config{WorkflowName: "wf-test"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer sd(ctx)

	// Simulate an existing Neatlogs parent (e.g. an explicit framework root).
	parentCtx, _, endParent := StartSpan(ctx, "user-root", "chain")

	_, span, end := StartProviderSpan(parentCtx, "google_genai.models.generate_content", attrs.KindLLM)
	span.SetAttributes(attribute.String(attrs.SpanKind, attrs.KindLLM))
	end()
	endParent()

	Flush(ctx)

	workflowRoots := 0
	for _, s := range sink.GetSpans() {
		if spanKindOf(s.Attributes) == attrs.KindWorkflow {
			workflowRoots++
		}
	}
	if workflowRoots != 0 {
		t.Errorf("auto-root must not fire under a recording parent; got %d workflow spans", workflowRoots)
	}
}

func spanKindOf(kvs []attribute.KeyValue) string {
	for _, kv := range kvs {
		if string(kv.Key) == attrs.SpanKind {
			return kv.Value.AsString()
		}
	}
	return ""
}

// Auto-root stamps sanitized session.name on the synthetic WORKFLOW root only,
// never on the child provider span nested beneath it.
func TestAutoRoot_StampsSessionNameOnWorkflowRootOnly(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	sd, err := Init(ctx, Config{WorkflowName: "wf-autoroot-session-name"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer sd(ctx)

	ctx = Identify(ctx, IdentifyOptions{
		SessionID:   "autoroot_sess",
		SessionName: "  Auto\u202e Root\tTitle sk-1234567890abcdef  ",
	})
	_, span, end := StartProviderSpan(ctx, "google_genai.models.generate_content", attrs.KindLLM)
	span.SetAttributes(attribute.String(attrs.SpanKind, attrs.KindLLM))
	end()
	if err := Flush(ctx); err != nil {
		t.Fatal(err)
	}

	var workflowRoot, llmChild tracetest.SpanStub
	var sawRoot, sawChild bool
	for _, s := range sink.GetSpans() {
		switch spanKindOf(s.Attributes) {
		case attrs.KindWorkflow:
			if !s.Parent.IsValid() {
				workflowRoot = s
				sawRoot = true
			}
		case attrs.KindLLM:
			llmChild = s
			sawChild = true
		}
	}
	if !sawRoot || !sawChild {
		t.Fatalf("expected both auto-root workflow (seen=%v) and llm child (seen=%v)", sawRoot, sawChild)
	}
	if v, ok := attrString(workflowRoot.Attributes, attrs.SessionName); !ok || v != "Auto Root Title [REDACTED]" {
		t.Errorf("auto-root session.name = %q (present %v), want %q", v, ok, "Auto Root Title [REDACTED]")
	}
	if v, ok := attrString(llmChild.Attributes, attrs.SessionName); ok {
		t.Errorf("llm child span must not carry session.name, got %q", v)
	}
}
