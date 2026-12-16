package neatlogs

import (
	"context"
	"path/filepath"
	"runtime"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	attrs "github.com/neatlogs/neatlogs-go/internal/attributes"
)

func TestManualSpansCaptureCallerSource(t *testing.T) {
	sink := tracetest.NewInMemoryExporter()
	ctx := context.Background()
	client, err := NewClient(ctx, Config{WorkflowName: "code-location"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown(ctx)
	ctx = client.Context(ctx)

	_, file, rootLine, _ := runtime.Caller(0)
	rootCtx, _, endRoot := Trace(ctx, "root")
	_, _, childLine, _ := runtime.Caller(0)
	_, _, endChild := StartSpan(rootCtx, "child", attrs.KindTool)
	_, _, endOverride := StartSpan(rootCtx, "override", attrs.KindTool,
		attribute.String("neatlogs.code.file.path", "mapped/tool.go"),
		attribute.Int("code.line.number", 72),
	)
	endChild()
	endOverride()
	endRoot()
	if err := client.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	for name, wantLine := range map[string]int{"root": rootLine + 1, "child": childLine + 1} {
		got := byName(sink, name).Attributes
		if path, _ := attrString(got, "neatlogs.code.file.path"); filepath.Base(path) != filepath.Base(file) {
			t.Errorf("%s source file = %q, want %q", name, path, file)
		}
		if line, _ := attrInt(got, "neatlogs.code.line.number"); line != int64(wantLine) {
			t.Errorf("%s source line = %d, want %d", name, line, wantLine)
		}
		if fn, _ := attrString(got, "neatlogs.code.function.name"); fn != "TestManualSpansCaptureCallerSource" {
			t.Errorf("%s source function = %q", name, fn)
		}
		if ns, _ := attrString(got, "neatlogs.code.namespace"); ns != "github.com/neatlogs/neatlogs-go" {
			t.Errorf("%s source namespace = %q", name, ns)
		}
	}
	override := byName(sink, "override").Attributes
	if path, _ := attrString(override, "neatlogs.code.file.path"); path != "mapped/tool.go" {
		t.Errorf("explicit source file = %q, want mapped/tool.go", path)
	}
	if revision, ok := attrString(override, codeFileRevisionKey); ok {
		t.Errorf("explicit source file confirmed by %q", revision)
	}
	if line, _ := attrInt(override, "neatlogs.code.line.number"); line != 72 {
		t.Errorf("explicit source line = %d, want 72", line)
	}
}

func TestStartSpanRejectsHTTPKind(t *testing.T) {
	ctx, span, end := StartSpan(context.Background(), "GET", "HTTP")
	defer end()
	if span.IsRecording() {
		t.Fatal("HTTP StartSpan must return a non-recording span")
	}
	if trace.SpanFromContext(ctx).SpanContext().IsValid() {
		t.Fatal("rejected HTTP span must not alter the caller context")
	}
}

func TestStartSpanPreservesCallerAttributesAtLimit(t *testing.T) {
	t.Setenv("OTEL_SPAN_ATTRIBUTE_COUNT_LIMIT", "3")
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	client, err := NewClient(ctx, Config{WorkflowName: "code-location"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown(ctx)

	_, _, end := StartSpan(client.Context(ctx), "limited", attrs.KindTool,
		attribute.String("neatlogs.test.attribute", "keep"),
		attribute.String("code.file.path", "mapped/tool.go"),
	)
	end()
	if err := client.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	exported := byName(sink, "limited").Attributes
	for key, want := range map[string]string{
		attrs.SpanKind:            attrs.KindTool,
		"neatlogs.test.attribute": "keep",
		"neatlogs.code.file.path": "mapped/tool.go",
	} {
		if value, _ := attrString(exported, key); value != want {
			t.Errorf("%s = %q, want %q", key, value, want)
		}
	}
	if _, found := attrInt(exported, "neatlogs.code.line.number"); found {
		t.Error("inferred code line must not take a slot from a caller attribute")
	}
}

func TestExporterDropsInjectedHTTPSpanAndCompletionMarker(t *testing.T) {
	sink := tracetest.NewInMemoryExporter()
	client, err := NewClient(
		context.Background(),
		Config{WorkflowName: "http-suppression"},
		WithExporter(sink),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown(context.Background())

	_, span := client.runtime.provider.Tracer(
		"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp",
	).Start(
		context.Background(),
		"GET",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("url.full", "https://example.com")),
	)
	span.End()
	if err := client.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := sink.GetSpans(); len(got) != 0 {
		t.Fatalf("HTTP transport emitted %d spans, want none", len(got))
	}
}

func TestExporterKeepsCanonicalSemanticSpanWithHTTPMetadata(t *testing.T) {
	sink := tracetest.NewInMemoryExporter()
	client, err := NewClient(
		context.Background(),
		Config{WorkflowName: "http-suppression"},
		WithExporter(sink),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown(context.Background())

	_, span := client.runtime.provider.Tracer(
		"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp",
	).Start(
		context.Background(),
		"rerank",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("neatlogs.span.kind", "RERANKER"),
			attribute.String("openinference.span.kind", "HTTP"),
			attribute.String("url.full", "https://provider.example/rerank"),
		),
	)
	span.End()
	if err := client.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := byName(sink, "rerank"); got.Name != "rerank" {
		t.Fatal("canonical semantic span carrying HTTP metadata was dropped")
	} else if kind, _ := attrString(got.Attributes, attrs.SpanKind); kind != "reranker" {
		t.Fatalf("canonical span kind = %q, want reranker", kind)
	}
}

func TestExporterKeepsCanonicalSemanticSpanWithIdentityMask(t *testing.T) {
	sink := tracetest.NewInMemoryExporter()
	client, err := NewClient(
		context.Background(),
		Config{
			WorkflowName: "http-suppression",
			Mask: func(_ context.Context, data SpanData) (*SpanData, error) {
				return &data, nil
			},
		},
		WithExporter(sink),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown(context.Background())

	_, span := client.runtime.provider.Tracer(
		"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp",
	).Start(
		context.Background(),
		"rerank-masked",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("neatlogs.span.kind", "RERANKER"),
			attribute.String("openinference.span.kind", "HTTP"),
			attribute.String("url.full", "https://provider.example/rerank"),
		),
	)
	span.End()
	if err := client.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	got := byName(sink, "rerank-masked")
	if got.Name != "rerank-masked" {
		t.Fatal("identity mask dropped canonical semantic span")
	}
	if kind, _ := attrString(got.Attributes, attrs.SpanKind); kind != "reranker" {
		t.Fatalf("canonical span kind = %q, want reranker", kind)
	}
}

func TestPostMaskHTTPRootDoesNotEmitCompletionMarker(t *testing.T) {
	sink := tracetest.NewInMemoryExporter()
	client, err := NewClient(
		context.Background(),
		Config{
			WorkflowName: "http-suppression",
			Mask: func(_ context.Context, data SpanData) (*SpanData, error) {
				if data.Name == "workflow" {
					for index := range data.Attributes {
						if string(data.Attributes[index].Key) == attrs.SpanKind {
							data.Attributes[index] = attribute.String(attrs.SpanKind, "HTTP")
						}
					}
				}
				return &data, nil
			},
		},
		WithExporter(sink),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown(context.Background())

	ctx := client.Context(context.Background())
	rootCtx, _, endRoot := Trace(ctx, "workflow")
	_, _, endTool := StartSpan(rootCtx, "tool", attrs.KindTool)
	endTool()
	endRoot()
	if err := client.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	spans := sink.GetSpans()
	if len(spans) != 1 || spans[0].Name != "tool" {
		t.Fatalf("exported spans = %v, want only retained tool", spanNames(spans))
	}
}

func spanNames(spans []tracetest.SpanStub) []string {
	names := make([]string, 0, len(spans))
	for _, span := range spans {
		names = append(names, span.Name)
	}
	return names
}

func attrString(kvs []attribute.KeyValue, key string) (string, bool) {
	for _, kv := range kvs {
		if string(kv.Key) == key {
			return kv.Value.AsString(), true
		}
	}
	return "", false
}

func byName(sink *tracetest.InMemoryExporter, name string) tracetest.SpanStub {
	for _, s := range sink.GetSpans() {
		if s.Name == name {
			return s
		}
	}
	return tracetest.SpanStub{}
}

func TestCompletionProcessorQueuesMarkerAfterRoot(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	shutdown, err := Init(ctx, Config{WorkflowName: "completion-order"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(ctx)

	_, _, end := Trace(ctx, "ordered.root")
	end()
	if err := Flush(ctx); err != nil {
		t.Fatal(err)
	}

	rootIndex, markerIndex := -1, -1
	for i, span := range sink.GetSpans() {
		switch span.Name {
		case "ordered.root":
			rootIndex = i
		case completionMarkerName:
			markerIndex = i
		}
	}
	if rootIndex < 0 || markerIndex < 0 || rootIndex >= markerIndex {
		t.Fatalf("export order root=%d marker=%d; completion processor must run after root exporter", rootIndex, markerIndex)
	}
}

// Trace stamps session + end-user identity (bound on ctx via Identify) on the
// WORKFLOW root.
func TestTrace_StampsIdentityOnRoot(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	sd, err := Init(ctx, Config{WorkflowName: "wf"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer sd(ctx)

	ctx = Identify(ctx, IdentifyOptions{
		SessionID:       "chat_123",
		EndUserID:       "user_456",
		EndUserMetadata: map[string]any{"plan": "pro"},
	})
	_, _, end := Trace(ctx, "chat_turn")
	end()
	Flush(ctx)

	root := byName(sink, "chat_turn")
	if root.Name != "chat_turn" {
		t.Fatal("expected a chat_turn workflow span")
	}
	if v, _ := attrString(root.Attributes, attrs.SessionID); v != "chat_123" {
		t.Errorf("session.id = %q, want chat_123", v)
	}
	if v, _ := attrString(root.Attributes, attrs.EndUserID); v != "user_456" {
		t.Errorf("end_user.id = %q, want user_456", v)
	}
	if v, _ := attrString(root.Attributes, attrs.EndUserMetadata); v != `{"plan":"pro"}` {
		t.Errorf("end_user.metadata = %q, want JSON", v)
	}
}

func TestSetTraceOutput_RecordsStructuredRootOutput(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	sd, err := Init(ctx, Config{WorkflowName: "wf"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer sd(ctx)

	_, root, end := Trace(ctx, "chat_turn")
	if err := SetTraceOutput(root, map[string]any{"answer": "sunny", "sources": 2}); err != nil {
		t.Fatal(err)
	}
	end()
	if err := Flush(ctx); err != nil {
		t.Fatal(err)
	}

	captured := byName(sink, "chat_turn")
	if got, ok := attrString(captured.Attributes, attrs.TraceOutput); !ok || got != `{"answer":"sunny","sources":2}` {
		t.Fatalf("trace output = %q (present %v), want canonical JSON", got, ok)
	}
}

func TestSetTraceOutput_RejectsUnencodableValue(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	sd, err := Init(ctx, Config{WorkflowName: "wf"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer sd(ctx)

	_, root, end := Trace(ctx, "chat_turn")
	if err := SetTraceOutput(root, make(chan int)); err == nil {
		t.Fatal("expected an encoding error")
	}
	end()
	if err := Flush(ctx); err != nil {
		t.Fatal(err)
	}

	captured := byName(sink, "chat_turn")
	if _, ok := attrString(captured.Attributes, attrs.TraceOutput); ok {
		t.Fatal("unencodable output must not set a partial trace output")
	}
}

func TestSetTraceInput_RecordsStructuredRootInput(t *testing.T) {
	ctx := context.Background()
	exporter := tracetest.NewInMemoryExporter()
	shutdown, err := Init(ctx, Config{WorkflowName: "root-input"}, WithExporter(exporter))
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(ctx)

	_, root, end := Trace(ctx, "workflow")
	if err := SetTraceInput(root, map[string]any{"question": "weather", "turn": 2}); err != nil {
		t.Fatal(err)
	}
	end()
	if err := Flush(ctx); err != nil {
		t.Fatal(err)
	}

	span := byName(exporter, "workflow")
	if got, ok := attrString(span.Attributes, attrs.Input); !ok || got != `{"question":"weather","turn":2}` {
		t.Fatalf("trace input = %q (present %v), want canonical JSON", got, ok)
	}
}

func TestTrace_StampsAdditiveSessionMetadata(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	sd, err := Init(ctx, Config{WorkflowName: "wf"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer sd(ctx)

	ctx = Identify(ctx, IdentifyOptions{
		SessionID:          "conversation_123",
		ParentSessionID:    "  project_456  ",
		SessionFeatureName: "  theme studio  ",
		SessionEntryPoint:  "  slack  ",
	})
	_, _, end := Trace(ctx, "chat_turn")
	end()
	Flush(ctx)

	root := byName(sink, "chat_turn")
	if v, _ := attrString(root.Attributes, attrs.SessionID); v != "conversation_123" {
		t.Errorf("session.id = %q, want conversation_123", v)
	}
	if v, _ := attrString(root.Attributes, attrs.SessionParentID); v != "project_456" {
		t.Errorf("session.parent_id = %q, want project_456", v)
	}
	if v, _ := attrString(root.Attributes, attrs.SessionFeatureName); v != "theme studio" {
		t.Errorf("session.feature.name = %q, want theme studio", v)
	}
	if v, _ := attrString(root.Attributes, attrs.SessionEntryPoint); v != "slack" {
		t.Errorf("session.entry_point = %q, want slack", v)
	}

	marker := byName(sink, completionMarkerName)
	for _, key := range []string{
		attrs.SessionID,
		attrs.SessionParentID,
		attrs.SessionFeatureName,
		attrs.SessionEntryPoint,
	} {
		rootValue, rootOK := attrString(root.Attributes, key)
		markerValue, markerOK := attrString(marker.Attributes, key)
		if !rootOK || !markerOK || markerValue != rootValue {
			t.Errorf("completion marker %s = %q (present %v), want root value %q", key, markerValue, markerOK, rootValue)
		}
	}
}

func TestTrace_IgnoresEmptyAndSelfParentSessionMetadata(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	sd, err := Init(ctx, Config{WorkflowName: "wf"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer sd(ctx)

	ctx = Identify(ctx, IdentifyOptions{
		SessionID:          "conversation_123",
		ParentSessionID:    "  conversation_123  ",
		SessionFeatureName: "  ",
		SessionEntryPoint:  "\t",
	})
	_, _, end := Trace(ctx, "chat_turn")
	end()
	Flush(ctx)

	root := byName(sink, "chat_turn")
	if v, _ := attrString(root.Attributes, attrs.SessionID); v != "conversation_123" {
		t.Errorf("session.id = %q, want conversation_123", v)
	}
	for _, key := range []string{attrs.SessionParentID, attrs.SessionFeatureName, attrs.SessionEntryPoint} {
		if _, ok := attrString(root.Attributes, key); ok {
			t.Errorf("%s must be absent", key)
		}
	}
}

// Calling Identify again overrides individual fields without clearing the others.
func TestIdentify_OverridesPerField(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	sd, err := Init(ctx, Config{WorkflowName: "wf"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer sd(ctx)

	ctx = Identify(ctx, IdentifyOptions{SessionID: "sess_a", EndUserID: "user_a"})
	ctx2 := Identify(ctx, IdentifyOptions{SessionID: "sess_b"}) // session only

	_, _, end := Trace(ctx2, "t")
	end()
	Flush(ctx)

	root := byName(sink, "t")
	if v, _ := attrString(root.Attributes, attrs.SessionID); v != "sess_b" {
		t.Errorf("session = %q, want sess_b (overridden)", v)
	}
	if v, _ := attrString(root.Attributes, attrs.EndUserID); v != "user_a" {
		t.Errorf("end_user = %q, want user_a (preserved)", v)
	}
}

// Identity is root-only: a Trace nested inside a recording span carries nothing.
func TestTrace_NestedChildNotStamped(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	sd, err := Init(ctx, Config{WorkflowName: "wf"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer sd(ctx)

	ctx = Identify(ctx, IdentifyOptions{SessionID: "chat_1", EndUserID: "u_1"})
	rootCtx, _, endRoot := Trace(ctx, "root")
	_, _, endChild := Trace(rootCtx, "child")
	endChild()
	endRoot()
	Flush(ctx)

	child := byName(sink, "child")
	if _, ok := attrString(child.Attributes, attrs.SessionID); ok {
		t.Error("child span must not carry session.id")
	}
	if _, ok := attrString(child.Attributes, attrs.EndUserID); ok {
		t.Error("child span must not carry end_user.id")
	}
	root := byName(sink, "root")
	if v, _ := attrString(root.Attributes, attrs.SessionID); v != "chat_1" {
		t.Errorf("root session = %q, want chat_1", v)
	}
}

// No identity bound → root carries neither attribute.
func TestTrace_NoIdentitySet(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	sd, err := Init(ctx, Config{WorkflowName: "wf"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer sd(ctx)

	_, _, end := Trace(ctx, "bare")
	end()
	Flush(ctx)

	root := byName(sink, "bare")
	if _, ok := attrString(root.Attributes, attrs.SessionID); ok {
		t.Error("expected no session.id when none set")
	}
	if _, ok := attrString(root.Attributes, attrs.EndUserID); ok {
		t.Error("expected no end_user.id when none set")
	}
}

// A bare provider span (auto-root) picks up identity bound on its context.
func TestAutoRoot_StampsContextIdentity(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	sd, err := Init(ctx, Config{WorkflowName: "wf"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer sd(ctx)

	ctx = Identify(ctx, IdentifyOptions{
		SessionID:       "ctx_session",
		EndUserID:       "ctx_user",
		EndUserMetadata: map[string]any{"plan": "pro"},
	})
	_, span, end := StartProviderSpan(ctx, "google_genai.models.generate_content", attrs.KindLLM)
	span.SetAttributes(attribute.String(attrs.SpanKind, attrs.KindLLM))
	end()
	Flush(ctx)

	var root tracetest.SpanStub
	var found bool
	for _, s := range sink.GetSpans() {
		if spanKindOf(s.Attributes) == attrs.KindWorkflow && !s.Parent.IsValid() {
			root = s
			found = true
		}
	}
	if !found {
		t.Fatal("expected an auto-root workflow span")
	}
	if v, _ := attrString(root.Attributes, attrs.SessionID); v != "ctx_session" {
		t.Errorf("auto-root session = %q, want ctx_session", v)
	}
	if v, _ := attrString(root.Attributes, attrs.EndUserID); v != "ctx_user" {
		t.Errorf("auto-root end_user = %q, want ctx_user", v)
	}
	if v, _ := attrString(root.Attributes, attrs.EndUserMetadata); v != `{"plan":"pro"}` {
		t.Errorf("auto-root end_user.metadata = %q, want JSON", v)
	}
}

// A raw span created directly from the private provider (the injected-tracer
// framework case, bypassing Trace() and the WrapGenAI auto-root) still picks up
// identity from Identify(ctx), via the identityProcessor.
func TestIdentityProcessor_StampsPrivateProviderRoot(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	sd, err := Init(ctx, Config{WorkflowName: "wf"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer sd(ctx)

	ctx = Identify(ctx, IdentifyOptions{
		SessionID:       "adk_session",
		EndUserID:       "adk_user",
		EndUserMetadata: map[string]any{"plan": "pro"},
	})

	// Simulate a framework that accepts the private provider/tracer explicitly.
	global.mu.Lock()
	tp := global.runtime.provider
	global.mu.Unlock()
	_, span := tp.Tracer("gcp.vertex.agent").Start(ctx, "adk.invoke")
	span.End()
	Flush(ctx)

	root := byName(sink, "adk.invoke")
	if root.Name != "adk.invoke" {
		t.Fatal("expected the adk.invoke span")
	}
	if v, _ := attrString(root.Attributes, attrs.SessionID); v != "adk_session" {
		t.Errorf("adk root session = %q, want adk_session", v)
	}
	if v, _ := attrString(root.Attributes, attrs.EndUserID); v != "adk_user" {
		t.Errorf("adk root end_user = %q, want adk_user", v)
	}
	if v, _ := attrString(root.Attributes, attrs.EndUserMetadata); v != `{"plan":"pro"}` {
		t.Errorf("adk root end_user.metadata = %q, want JSON", v)
	}
}
