package neatlogs

import (
	"context"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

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
	if fn, _ := attrString(override, "neatlogs.code.function.name"); fn != "TestManualSpansCaptureCallerSource" {
		t.Errorf("override source function = %q, want TestManualSpansCaptureCallerSource", fn)
	}
	if ns, _ := attrString(override, "neatlogs.code.namespace"); ns != "github.com/neatlogs/neatlogs-go" {
		t.Errorf("override source namespace = %q, want github.com/neatlogs/neatlogs-go", ns)
	}

	t.Run("partial file path overrides preserve non-overridden inferred code location", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			explicitKey string
			exportedKey string
			pathValue   string
			expectNoNL  bool
		}{
			{
				name:        "neatlogs.code.file.path",
				explicitKey: codeFilePathKey,
				exportedKey: codeFilePathKey,
				pathValue:   "mapped/neatlogs.go",
			},
			{
				name:        "code.file.path",
				explicitKey: "code.file.path",
				exportedKey: codeFilePathKey,
				pathValue:   "mapped/otel.go",
			},
			{
				name:        "code.filepath",
				explicitKey: "code.filepath",
				exportedKey: "code.filepath",
				pathValue:   "mapped/legacy.go",
				expectNoNL:  true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				subSink := tracetest.NewInMemoryExporter()
				subClient, err := NewClient(context.Background(), Config{WorkflowName: "code-location-partial"}, WithExporter(subSink))
				if err != nil {
					t.Fatal(err)
				}
				defer subClient.Shutdown(context.Background())

				pc, _, line, _ := runtime.Caller(0)
				_, _, end := StartSpan(subClient.Context(context.Background()), "partial", attrs.KindTool,
					attribute.String(tc.explicitKey, tc.pathValue),
				)
				end()
				if err := subClient.Flush(context.Background()); err != nil {
					t.Fatal(err)
				}

				wantNS, wantFn := splitFunction(runtime.FuncForPC(pc).Name())
				got := byName(subSink, "partial").Attributes
				if gotPath, ok := attrString(got, tc.exportedKey); !ok || gotPath != tc.pathValue {
					t.Errorf("%s = %q (present %v), want %q", tc.exportedKey, gotPath, ok, tc.pathValue)
				}
				if tc.expectNoNL {
					if inferredPath, ok := attrString(got, codeFilePathKey); ok {
						t.Errorf("unexpected inferred %s = %q alongside explicit %s", codeFilePathKey, inferredPath, tc.explicitKey)
					}
				}
				if revision, ok := attrString(got, codeFileRevisionKey); ok {
					t.Errorf("explicit %s must omit %s, got %q", tc.explicitKey, codeFileRevisionKey, revision)
				}
				if gotLine, ok := attrInt(got, "neatlogs.code.line.number"); !ok || gotLine != int64(line+1) {
					t.Errorf("neatlogs.code.line.number = %d (present %v), want %d", gotLine, ok, line+1)
				}
				if gotFn, ok := attrString(got, "neatlogs.code.function.name"); !ok || gotFn != wantFn {
					t.Errorf("neatlogs.code.function.name = %q (present %v), want %q", gotFn, ok, wantFn)
				}
				if gotNS, ok := attrString(got, "neatlogs.code.namespace"); !ok || gotNS != wantNS {
					t.Errorf("neatlogs.code.namespace = %q (present %v), want %q", gotNS, ok, wantNS)
				}
			})
		}
	})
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
	t.Run("with file path override", func(t *testing.T) {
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
	})

	t.Run("without file path override", func(t *testing.T) {
		t.Setenv("OTEL_SPAN_ATTRIBUTE_COUNT_LIMIT", "3")
		t.Setenv("NEATLOGS_CAPTURE_CODE_LOCATION", "true")
		ctx := context.Background()
		sink := tracetest.NewInMemoryExporter()
		client, err := NewClient(ctx, Config{WorkflowName: "code-location-no-override"}, WithExporter(sink))
		if err != nil {
			t.Fatal(err)
		}
		defer client.Shutdown(ctx)

		_, _, end := StartSpan(client.Context(ctx), "limited_no_path", attrs.KindTool,
			attribute.String("neatlogs.test.attribute", "keep"),
			attribute.String("neatlogs.test.second", "keep-second"),
		)
		end()
		if err := client.Flush(ctx); err != nil {
			t.Fatal(err)
		}

		exported := byName(sink, "limited_no_path").Attributes
		for key, want := range map[string]string{
			attrs.SpanKind:            attrs.KindTool,
			"neatlogs.test.attribute": "keep",
			"neatlogs.test.second":    "keep-second",
		} {
			if value, ok := attrString(exported, key); !ok || value != want {
				t.Errorf("%s = %q (present %v), want %q", key, value, ok, want)
			}
		}
		for _, kv := range exported {
			if strings.HasPrefix(string(kv.Key), "neatlogs.code.") {
				t.Errorf("inferred %s took a slot from caller attributes at limit", kv.Key)
			}
		}
	})

	t.Run("without file path override uses spare slot when available", func(t *testing.T) {
		t.Setenv("OTEL_SPAN_ATTRIBUTE_COUNT_LIMIT", "4")
		t.Setenv("NEATLOGS_CAPTURE_CODE_LOCATION", "true")
		ctx := context.Background()
		sink := tracetest.NewInMemoryExporter()
		client, err := NewClient(ctx, Config{WorkflowName: "code-location-spare-slot"}, WithExporter(sink))
		if err != nil {
			t.Fatal(err)
		}
		defer client.Shutdown(ctx)

		_, _, end := StartSpan(client.Context(ctx), "spare_slot_no_path", attrs.KindTool,
			attribute.String("neatlogs.test.attribute", "keep"),
			attribute.String("neatlogs.test.second", "keep-second"),
		)
		end()
		if err := client.Flush(ctx); err != nil {
			t.Fatal(err)
		}

		exported := byName(sink, "spare_slot_no_path").Attributes
		for key, want := range map[string]string{
			attrs.SpanKind:            attrs.KindTool,
			"neatlogs.test.attribute": "keep",
			"neatlogs.test.second":    "keep-second",
		} {
			if value, ok := attrString(exported, key); !ok || value != want {
				t.Errorf("%s = %q (present %v), want %q", key, value, ok, want)
			}
		}
		if filePath, ok := attrString(exported, codeFilePathKey); !ok || filepath.Base(filePath) != "trace_test.go" {
			t.Errorf("expected 4th spare slot to carry inferred %s, got %q (present %v)", codeFilePathKey, filePath, ok)
		}
	})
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

func TestTrace_StampsSanitizedSessionNameOnRootOnly(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	sd, err := Init(ctx, Config{WorkflowName: "wf"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer sd(ctx)

	ctx = Identify(ctx, IdentifyOptions{
		SessionID:   "chat_named_1",
		SessionName: "  Billing\tHelp\u202e sk-1234567890abcdef  ",
		EndUserID:   "user_1",
	})
	rootCtx, _, endRoot := Trace(ctx, "named_root")
	_, _, endChildTrace := Trace(rootCtx, "named_child_trace")
	endChildTrace()
	_, _, endChildTool := StartSpan(rootCtx, "named_child_tool", attrs.KindTool)
	endChildTool()
	endRoot()
	if err := Flush(ctx); err != nil {
		t.Fatal(err)
	}

	root := byName(sink, "named_root")
	if v, ok := attrString(root.Attributes, attrs.SessionName); !ok || v != "Billing Help [REDACTED]" {
		t.Errorf("root session.name = %q (present %v), want %q", v, ok, "Billing Help [REDACTED]")
	}
	marker := byName(sink, completionMarkerName)
	if v, ok := attrString(marker.Attributes, attrs.SessionName); !ok || v != "Billing Help [REDACTED]" {
		t.Errorf("completion marker session.name = %q (present %v), want %q", v, ok, "Billing Help [REDACTED]")
	}
	for _, childName := range []string{"named_child_trace", "named_child_tool"} {
		child := byName(sink, childName)
		if child.Name != childName {
			t.Fatalf("missing child span %s", childName)
		}
		if v, ok := attrString(child.Attributes, attrs.SessionName); ok {
			t.Errorf("child span %s must not carry session.name, got %q", childName, v)
		}
	}
}

func TestTrace_OmitsWhitespaceOnlySessionName(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	sd, err := Init(ctx, Config{WorkflowName: "wf"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer sd(ctx)

	ctx = Identify(ctx, IdentifyOptions{
		SessionID:   "chat_ws_1",
		SessionName: "  \t\r\n\x00\u202e  ",
	})
	_, _, end := Trace(ctx, "ws_root")
	end()
	if err := Flush(ctx); err != nil {
		t.Fatal(err)
	}

	root := byName(sink, "ws_root")
	if v, ok := attrString(root.Attributes, attrs.SessionName); ok {
		t.Errorf("whitespace-only session.name must be omitted, got %q", v)
	}
	marker := byName(sink, completionMarkerName)
	if v, ok := attrString(marker.Attributes, attrs.SessionName); ok {
		t.Errorf("completion marker must omit empty session.name, got %q", v)
	}
}

func TestStartSpan_ExplicitSessionNamePrecedenceAndSanitization(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	sd, err := Init(ctx, Config{WorkflowName: "wf"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer sd(ctx)

	identifiedCtx := Identify(ctx, IdentifyOptions{
		SessionID:   "sess_explicit",
		SessionName: "Context Session Name",
	})

	// Explicit attribute on StartSpan wins over Identify context and is sanitized.
	_, _, endExplicit := StartSpan(
		identifiedCtx,
		"explicit_root",
		attrs.KindWorkflow,
		attribute.String(attrs.SessionName, "  Explicit\nTitle\u202e nli_1234567890ab  "),
	)
	endExplicit()

	// Explicit whitespace-only attribute on StartSpan omits neatlogs.session.name
	// without falling back to or leaking the raw whitespace value.
	_, _, endWhitespace := StartSpan(
		identifiedCtx,
		"explicit_ws_root",
		attrs.KindWorkflow,
		attribute.String(attrs.SessionName, "  \t\x00  "),
	)
	endWhitespace()

	// Post-start SetAttributes is also sanitized before export.
	_, lateSpan, endLate := Trace(ctx, "late_attr_root")
	lateSpan.SetAttributes(attribute.String(attrs.SessionName, "  Late\tBearer abcdef0123456789  "))
	endLate()

	if err := Flush(ctx); err != nil {
		t.Fatal(err)
	}

	explicitRoot := byName(sink, "explicit_root")
	if v, ok := attrString(explicitRoot.Attributes, attrs.SessionName); !ok || v != "Explicit Title [REDACTED]" {
		t.Errorf("explicit_root session.name = %q (present %v), want %q", v, ok, "Explicit Title [REDACTED]")
	}

	wsRoot := byName(sink, "explicit_ws_root")
	if v, ok := attrString(wsRoot.Attributes, attrs.SessionName); ok {
		t.Errorf("explicit_ws_root must omit session.name, got %q", v)
	}

	lateRoot := byName(sink, "late_attr_root")
	if v, ok := attrString(lateRoot.Attributes, attrs.SessionName); !ok || v != "Late [REDACTED]" {
		t.Errorf("late_attr_root session.name = %q (present %v), want %q", v, ok, "Late [REDACTED]")
	}
}

func TestTrace_NestedIdentifySessionNameResetAndPreservation(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	sd, err := Init(ctx, Config{WorkflowName: "wf"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer sd(ctx)

	parentCtx := Identify(ctx, IdentifyOptions{
		SessionID:   "sess_parent",
		SessionName: "Parent Session Title",
		EndUserID:   "user_a",
	})

	// Nested Identify with EndUserID-only preserves SessionName.
	endUserCtx := Identify(parentCtx, IdentifyOptions{EndUserID: "user_b"})
	_, _, endEndUser := Trace(endUserCtx, "end_user_only_root")
	endEndUser()

	// Nested Identify with same SessionID preserves SessionName.
	sameSessCtx := Identify(parentCtx, IdentifyOptions{SessionID: "sess_parent"})
	_, _, endSameSess := Trace(sameSessCtx, "same_session_root")
	endSameSess()

	// Nested Identify with changed SessionID clears SessionName.
	childSessCtx := Identify(parentCtx, IdentifyOptions{SessionID: "sess_child"})
	_, _, endChildSess := Trace(childSessCtx, "changed_session_root")
	endChildSess()

	// Nested Identify with changed SessionID and explicit SessionName uses the new title.
	childNamedCtx := Identify(parentCtx, IdentifyOptions{
		SessionID:   "sess_child_2",
		SessionName: "Child Session Title",
	})
	_, _, endChildNamed := Trace(childNamedCtx, "changed_session_named_root")
	endChildNamed()

	if err := Flush(ctx); err != nil {
		t.Fatal(err)
	}

	if v, ok := attrString(byName(sink, "end_user_only_root").Attributes, attrs.SessionName); !ok || v != "Parent Session Title" {
		t.Errorf("end_user_only_root session.name = %q (present %v), want Parent Session Title", v, ok)
	}
	if v, ok := attrString(byName(sink, "same_session_root").Attributes, attrs.SessionName); !ok || v != "Parent Session Title" {
		t.Errorf("same_session_root session.name = %q (present %v), want Parent Session Title", v, ok)
	}
	changedRoot := byName(sink, "changed_session_root")
	if v, _ := attrString(changedRoot.Attributes, attrs.SessionID); v != "sess_child" {
		t.Errorf("changed_session_root session.id = %q, want sess_child", v)
	}
	if v, ok := attrString(changedRoot.Attributes, attrs.SessionName); ok {
		t.Errorf("changed_session_root must not inherit parent session.name, got %q", v)
	}
	if v, ok := attrString(byName(sink, "changed_session_named_root").Attributes, attrs.SessionName); !ok || v != "Child Session Title" {
		t.Errorf("changed_session_named_root session.name = %q (present %v), want Child Session Title", v, ok)
	}
}

func TestIdentityProcessor_PrivateProviderSessionNameRootOnlyAndExplicit(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	sd, err := Init(ctx, Config{WorkflowName: "wf"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer sd(ctx)

	ctx = Identify(ctx, IdentifyOptions{
		SessionID:   "adk_sess",
		SessionName: "ADK Context Title",
	})

	global.mu.Lock()
	tp := global.runtime.provider
	global.mu.Unlock()

	rootCtx, rootSpan := tp.Tracer("gcp.vertex.agent").Start(ctx, "adk.root")
	_, childSpan := tp.Tracer("gcp.vertex.agent").Start(rootCtx, "adk.child")
	childSpan.End()
	rootSpan.End()

	_, explicitSpan := tp.Tracer("gcp.vertex.agent").Start(
		ctx,
		"adk.explicit",
		trace.WithAttributes(attribute.String(attrs.SessionName, "  Explicit ADK  ")),
	)
	explicitSpan.End()

	if err := Flush(ctx); err != nil {
		t.Fatal(err)
	}

	if v, ok := attrString(byName(sink, "adk.root").Attributes, attrs.SessionName); !ok || v != "ADK Context Title" {
		t.Errorf("adk.root session.name = %q (present %v), want ADK Context Title", v, ok)
	}
	if v, ok := attrString(byName(sink, "adk.child").Attributes, attrs.SessionName); ok {
		t.Errorf("adk.child must not carry session.name, got %q", v)
	}
	if v, ok := attrString(byName(sink, "adk.explicit").Attributes, attrs.SessionName); !ok || v != "Explicit ADK" {
		t.Errorf("adk.explicit session.name = %q (present %v), want Explicit ADK", v, ok)
	}
}

func TestMask_ReceivesSanitizedSessionNameAndPropagatesToCompletionMarker(t *testing.T) {
	sink := tracetest.NewInMemoryExporter()
	var seenByMask string
	client, err := NewClient(
		context.Background(),
		Config{
			WorkflowName: "mask-session-name",
			Mask: func(_ context.Context, data SpanData) (*SpanData, error) {
				for i := range data.Attributes {
					if string(data.Attributes[i].Key) == attrs.SessionName {
						seenByMask = data.Attributes[i].Value.AsString()
						data.Attributes[i] = attribute.String(attrs.SessionName, "Masked Title")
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

	ctx := Identify(client.Context(context.Background()), IdentifyOptions{
		SessionID:   "sess_mask",
		SessionName: "Ticket sk-1234567890abcdef",
	})
	_, _, end := Trace(ctx, "masked_root")
	end()
	if err := client.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	if seenByMask != "Ticket [REDACTED]" {
		t.Errorf("Mask saw session.name = %q, want pre-sanitized %q", seenByMask, "Ticket [REDACTED]")
	}
	if v, ok := attrString(byName(sink, "masked_root").Attributes, attrs.SessionName); !ok || v != "Masked Title" {
		t.Errorf("masked_root session.name = %q (present %v), want Masked Title", v, ok)
	}
	if v, ok := attrString(byName(sink, completionMarkerName).Attributes, attrs.SessionName); !ok || v != "Masked Title" {
		t.Errorf("completion marker session.name = %q (present %v), want Masked Title", v, ok)
	}
}

func completionMarkerFor(sink *tracetest.InMemoryExporter, root tracetest.SpanStub) tracetest.SpanStub {
	for _, s := range sink.GetSpans() {
		if s.Name == completionMarkerName && s.Parent.SpanID() == root.SpanContext.SpanID() {
			return s
		}
	}
	return tracetest.SpanStub{}
}

func countAttrKey(kvs []attribute.KeyValue, key string) int {
	n := 0
	for _, kv := range kvs {
		if string(kv.Key) == key {
			n++
		}
	}
	return n
}

func assertNoInternalSessionAttrs(t *testing.T, label string, kvs []attribute.KeyValue) {
	t.Helper()
	for _, kv := range kvs {
		k := string(kv.Key)
		if k == internalContextSessionIDKey || k == internalContextSessionNameKey {
			t.Errorf("%s leaked internal attribute %s=%q", label, k, kv.Value.AsString())
		}
	}
}

func TestRootSpan_SessionIDOverrideDoesNotClobberOrInheritStaleSessionName(t *testing.T) {
	sink := tracetest.NewInMemoryExporter()
	var maskSawInternal bool
	client, err := NewClient(
		context.Background(),
		Config{
			WorkflowName: "session-override",
			Mask: func(_ context.Context, data SpanData) (*SpanData, error) {
				for _, kv := range data.Attributes {
					if string(kv.Key) == internalContextSessionIDKey || string(kv.Key) == internalContextSessionNameKey {
						maskSawInternal = true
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

	identifiedCtx := Identify(client.Context(context.Background()), IdentifyOptions{
		SessionID:   "sess_A",
		SessionName: "Title A",
	})

	// 1. StartSpan overrides neatlogs.session.id -> keeps sess_B, omits Title A.
	_, _, endStartNeatlogs := StartSpan(
		identifiedCtx,
		"override_start_neatlogs_id",
		attrs.KindWorkflow,
		attribute.String(attrs.SessionID, "sess_B"),
	)
	endStartNeatlogs()

	// 2. StartSpan overrides vendor session.id -> normalizes to sess_B, omits Title A.
	_, _, endStartVendor := StartSpan(
		identifiedCtx,
		"override_start_vendor_id",
		attrs.KindWorkflow,
		attribute.String("session.id", "sess_B"),
	)
	endStartVendor()

	// 3. Post-start SetAttributes overrides neatlogs.session.id -> keeps sess_B, drops Title A.
	_, postNeatlogsSpan, endPostNeatlogs := Trace(identifiedCtx, "override_post_neatlogs_id")
	postNeatlogsSpan.SetAttributes(attribute.String(attrs.SessionID, "sess_B"))
	endPostNeatlogs()

	// 4. Post-start SetAttributes overrides vendor session.id -> normalizes to sess_B, drops Title A.
	_, postVendorSpan, endPostVendor := Trace(identifiedCtx, "override_post_vendor_id")
	postVendorSpan.SetAttributes(attribute.String("session.id", "sess_B"))
	endPostVendor()

	// 5. StartSpan overrides neatlogs.session.id AND supplies explicit neatlogs.session.name -> preserves explicit title.
	_, _, endStartBoth := StartSpan(
		identifiedCtx,
		"override_start_with_name",
		attrs.KindWorkflow,
		attribute.String(attrs.SessionID, "sess_B"),
		attribute.String(attrs.SessionName, "  Title\tB  "),
	)
	endStartBoth()

	// 6. StartSpan overrides vendor session.id AND supplies explicit neatlogs.session.name -> preserves explicit title.
	_, _, endStartVendorBoth := StartSpan(
		identifiedCtx,
		"override_start_vendor_with_name",
		attrs.KindWorkflow,
		attribute.String("session.id", "sess_B"),
		attribute.String(attrs.SessionName, "  Vendor Title B  "),
	)
	endStartVendorBoth()

	// 7. Post-start SetAttributes overrides neatlogs.session.id AND supplies explicit neatlogs.session.name -> preserves explicit title.
	_, postBothSpan, endPostBoth := Trace(identifiedCtx, "override_post_with_name")
	postBothSpan.SetAttributes(
		attribute.String(attrs.SessionID, "sess_B"),
		attribute.String(attrs.SessionName, "  Post Title B  "),
	)
	endPostBoth()

	// 8. StartSpan passes the SAME session.id as context -> inherits Title A.
	_, _, endSameID := StartSpan(
		identifiedCtx,
		"same_start_session_id",
		attrs.KindWorkflow,
		attribute.String(attrs.SessionID, "sess_A"),
	)
	endSameID()

	if err := client.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if maskSawInternal {
		t.Fatal("Config.Mask observed internal session-tracking marker attribute")
	}

	cases := []struct {
		spanName     string
		wantID       string
		wantName     string
		wantNamePres bool
	}{
		{spanName: "override_start_neatlogs_id", wantID: "sess_B", wantNamePres: false},
		{spanName: "override_start_vendor_id", wantID: "sess_B", wantNamePres: false},
		{spanName: "override_post_neatlogs_id", wantID: "sess_B", wantNamePres: false},
		{spanName: "override_post_vendor_id", wantID: "sess_B", wantNamePres: false},
		{spanName: "override_start_with_name", wantID: "sess_B", wantName: "Title B", wantNamePres: true},
		{spanName: "override_start_vendor_with_name", wantID: "sess_B", wantName: "Vendor Title B", wantNamePres: true},
		{spanName: "override_post_with_name", wantID: "sess_B", wantName: "Post Title B", wantNamePres: true},
		{spanName: "same_start_session_id", wantID: "sess_A", wantName: "Title A", wantNamePres: true},
	}

	for _, tc := range cases {
		t.Run(tc.spanName, func(t *testing.T) {
			root := byName(sink, tc.spanName)
			if root.Name != tc.spanName {
				t.Fatalf("missing root span %s", tc.spanName)
			}
			marker := completionMarkerFor(sink, root)
			if marker.Name != completionMarkerName {
				t.Fatalf("missing completion marker for %s", tc.spanName)
			}

			for label, kvs := range map[string][]attribute.KeyValue{
				"root":   root.Attributes,
				"marker": marker.Attributes,
			} {
				assertNoInternalSessionAttrs(t, label, kvs)
				gotID, okID := attrString(kvs, attrs.SessionID)
				if !okID || gotID != tc.wantID {
					t.Errorf("%s session.id = %q (present %v), want %q", label, gotID, okID, tc.wantID)
				}
				gotName, okName := attrString(kvs, attrs.SessionName)
				if okName != tc.wantNamePres || (tc.wantNamePres && gotName != tc.wantName) {
					t.Errorf("%s session.name = %q (present %v), want %q (present %v)", label, gotName, okName, tc.wantName, tc.wantNamePres)
				}
			}
		})
	}
}

func TestMask_PostMaskSessionNameDeduplicationAndSanitization(t *testing.T) {
	sink := tracetest.NewInMemoryExporter()
	client, err := NewClient(
		context.Background(),
		Config{
			WorkflowName: "mask-session-name-post-sanitize",
			Mask: func(_ context.Context, data SpanData) (*SpanData, error) {
				switch data.Name {
				case "mask_dup_and_secret":
					data.Attributes = append(
						data.Attributes,
						attribute.String(attrs.SessionName, "  Updated\tsk-1234567890abcdef  "),
					)
				case "mask_clear_with_whitespace":
					data.Attributes = append(
						data.Attributes,
						attribute.String(attrs.SessionName, "   \t\u200b  "),
					)
				case "mask_overlong_emoji":
					data.Attributes = append(
						data.Attributes,
						attribute.String(attrs.SessionName, strings.Repeat("🚀", 260)),
					)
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

	ctx := Identify(client.Context(context.Background()), IdentifyOptions{
		SessionID:   "sess_mask_post",
		SessionName: "Initial Title",
	})

	for _, name := range []string{"mask_dup_and_secret", "mask_clear_with_whitespace", "mask_overlong_emoji"} {
		_, _, end := Trace(ctx, name)
		end()
	}
	if err := client.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	t.Run("duplicate appended by Mask is deduplicated and scrubbed", func(t *testing.T) {
		root := byName(sink, "mask_dup_and_secret")
		marker := completionMarkerFor(sink, root)
		for label, kvs := range map[string][]attribute.KeyValue{"root": root.Attributes, "marker": marker.Attributes} {
			if count := countAttrKey(kvs, attrs.SessionName); count != 1 {
				t.Fatalf("%s session.name count = %d, want 1", label, count)
			}
			if got, ok := attrString(kvs, attrs.SessionName); !ok || got != "Updated [REDACTED]" {
				t.Errorf("%s session.name = %q (present %v), want %q", label, got, ok, "Updated [REDACTED]")
			}
		}
	})

	t.Run("whitespace appended by Mask omits session.name", func(t *testing.T) {
		root := byName(sink, "mask_clear_with_whitespace")
		marker := completionMarkerFor(sink, root)
		for label, kvs := range map[string][]attribute.KeyValue{"root": root.Attributes, "marker": marker.Attributes} {
			if count := countAttrKey(kvs, attrs.SessionName); count != 0 {
				t.Fatalf("%s session.name count = %d, want 0", label, count)
			}
		}
	})

	t.Run("overlong value written by Mask is capped to 255 runes", func(t *testing.T) {
		root := byName(sink, "mask_overlong_emoji")
		marker := completionMarkerFor(sink, root)
		want := strings.Repeat("🚀", maxSessionNameRunes)
		for label, kvs := range map[string][]attribute.KeyValue{"root": root.Attributes, "marker": marker.Attributes} {
			if count := countAttrKey(kvs, attrs.SessionName); count != 1 {
				t.Fatalf("%s session.name count = %d, want 1", label, count)
			}
			got, ok := attrString(kvs, attrs.SessionName)
			if !ok || !utf8.ValidString(got) || utf8.RuneCountInString(got) != maxSessionNameRunes || got != want {
				t.Errorf("%s session.name runes = %d (present %v), want %d", label, utf8.RuneCountInString(got), ok, maxSessionNameRunes)
			}
		}
	})
}

func TestRootSpan_SessionIDOverrideAtTightAttributeLimit(t *testing.T) {
	for _, captureCode := range []string{"true", "false"} {
		t.Run("capture_code_"+captureCode, func(t *testing.T) {
			t.Setenv("OTEL_SPAN_ATTRIBUTE_COUNT_LIMIT", "3")
			t.Setenv("NEATLOGS_CAPTURE_CODE_LOCATION", captureCode)

			sink := tracetest.NewInMemoryExporter()
			client, err := NewClient(context.Background(), Config{WorkflowName: "tight-limit-override"}, WithExporter(sink))
			if err != nil {
				t.Fatal(err)
			}
			defer client.Shutdown(context.Background())

			ctx := Identify(client.Context(context.Background()), IdentifyOptions{
				SessionID:   "sess_A",
				SessionName: "Title A",
			})
			_, span, end := Trace(ctx, "tight_override_root")
			span.SetAttributes(attribute.String(attrs.SessionID, "sess_B"))
			end()
			if err := client.Flush(context.Background()); err != nil {
				t.Fatal(err)
			}

			root := byName(sink, "tight_override_root")
			if root.Name != "tight_override_root" {
				t.Fatal("missing tight_override_root")
			}
			marker := completionMarkerFor(sink, root)
			if marker.Name != completionMarkerName {
				t.Fatal("missing completion marker for tight_override_root")
			}
			for label, kvs := range map[string][]attribute.KeyValue{
				"root":   root.Attributes,
				"marker": marker.Attributes,
			} {
				assertNoInternalSessionAttrs(t, label, kvs)
				if gotID, ok := attrString(kvs, attrs.SessionID); !ok || gotID != "sess_B" {
					t.Errorf("%s session.id = %q (present %v), want sess_B", label, gotID, ok)
				}
				if gotName, ok := attrString(kvs, attrs.SessionName); ok {
					t.Errorf("%s retained stale session.name = %q", label, gotName)
				}
			}
			if pending := client.runtime.contextSessions.len(); pending != 0 {
				t.Fatalf("contextSessions retained %d entries after export, want 0", pending)
			}
		})
	}
}

func TestRootSpan_SessionNameZeroInternalSlotsAndDatasetCaptureAtLimit(t *testing.T) {
	t.Setenv("OTEL_SPAN_ATTRIBUTE_COUNT_LIMIT", "5")
	t.Setenv("NEATLOGS_CAPTURE_CODE_LOCATION", "false")

	sink := tracetest.NewInMemoryExporter()
	telemetry, err := NewClient(context.Background(), Config{WorkflowName: "five-slot-dataset"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer telemetry.Shutdown(context.Background())

	datasetClient := datasetTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/abort"):
			t.Errorf("dataset capture unexpectedly aborted: %s", r.URL.Path)
			datasetCaptureReply(w, "cancelled")
		case strings.HasSuffix(r.URL.Path, "/complete"):
			datasetCaptureReply(w, "queued")
		default:
			datasetCaptureReply(w, "recording")
		}
	})

	receipt, err := datasetClient.Capture(
		context.Background(),
		telemetry,
		CaptureDatasetOptions{
			Environment: "ci",
			Destination: DatasetDestination{DatasetID: datasetTestID},
		},
		func(ctx context.Context) error {
			ctx = Identify(ctx, IdentifyOptions{
				SessionID:   "sess_A",
				SessionName: "Title A",
				EndUserID:   "user_1",
			})
			_, root, end := Trace(ctx, "five_slot_root")
			if err := SetTraceOutput(root, map[string]any{"status": "ok"}); err != nil {
				end()
				return err
			}
			end()
			return nil
		},
	)
	if err != nil {
		t.Fatalf("DatasetClient.Capture failed at 5-attribute limit: %v", err)
	}
	if receipt.State != "queued" {
		t.Fatalf("receipt.State = %q, want queued", receipt.State)
	}

	root := byName(sink, "five_slot_root")
	if root.Name != "five_slot_root" {
		t.Fatal("missing five_slot_root")
	}
	if root.DroppedAttributes != 0 {
		t.Fatalf("root.DroppedAttributes = %d, want 0", root.DroppedAttributes)
	}
	assertNoInternalSessionAttrs(t, "root", root.Attributes)
	for key, want := range map[string]string{
		attrs.SpanKind:    attrs.KindWorkflow,
		attrs.SessionID:   "sess_A",
		attrs.SessionName: "Title A",
		attrs.EndUserID:   "user_1",
		attrs.TraceOutput: `{"status":"ok"}`,
	} {
		if got, ok := attrString(root.Attributes, key); !ok || got != want {
			t.Errorf("root %s = %q (present %v), want %q", key, got, ok, want)
		}
	}
	marker := completionMarkerFor(sink, root)
	if marker.Name != completionMarkerName {
		t.Fatal("missing completion marker")
	}
	assertNoInternalSessionAttrs(t, "marker", marker.Attributes)
	for key, want := range map[string]string{
		attrs.SessionID:   "sess_A",
		attrs.SessionName: "Title A",
		attrs.EndUserID:   "user_1",
	} {
		if got, ok := attrString(marker.Attributes, key); !ok || got != want {
			t.Errorf("marker %s = %q (present %v), want %q", key, got, ok, want)
		}
	}
	if pending := telemetry.runtime.contextSessions.len(); pending != 0 {
		t.Fatalf("contextSessions retained %d entries after export, want 0", pending)
	}
}

func TestRootSpan_IdentifyAttributesTakePriorityOverInferredCodeLocation(t *testing.T) {
	t.Setenv("OTEL_SPAN_ATTRIBUTE_COUNT_LIMIT", "5")
	t.Setenv("NEATLOGS_CAPTURE_CODE_LOCATION", "true")

	sink := tracetest.NewInMemoryExporter()
	client, err := NewClient(context.Background(), Config{WorkflowName: "identify-priority"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown(context.Background())

	ctx := Identify(client.Context(context.Background()), IdentifyOptions{
		SessionID:   "sess_A",
		SessionName: "Title A",
		EndUserID:   "user_1",
	})
	rootCtx, _, end := Trace(ctx, "priority_root")
	if _, leaked := manualCodeLocationFromContext(rootCtx); leaked {
		t.Fatal("Trace leaked internal manual code-location context onto returned child context")
	}
	end()
	if err := client.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	root := byName(sink, "priority_root")
	if root.Name != "priority_root" {
		t.Fatal("missing priority_root")
	}
	assertNoInternalSessionAttrs(t, "root", root.Attributes)
	for key, want := range map[string]string{
		attrs.SpanKind:    attrs.KindWorkflow,
		attrs.SessionID:   "sess_A",
		attrs.SessionName: "Title A",
		attrs.EndUserID:   "user_1",
	} {
		if got, ok := attrString(root.Attributes, key); !ok || got != want {
			t.Errorf("root %s = %q (present %v), want %q", key, got, ok, want)
		}
	}
	if filePath, ok := attrString(root.Attributes, codeFilePathKey); !ok || filepath.Base(filePath) != "trace_test.go" {
		t.Errorf("expected spare 5th slot to carry inferred %s, got %q (present %v)", codeFilePathKey, filePath, ok)
	}
	if pending := client.runtime.contextSessions.len(); pending != 0 {
		t.Fatalf("contextSessions retained %d entries after export, want 0", pending)
	}
}

func TestRootSpan_DefensiveStrippingAndUnsampledOrDisabledNoSessionStoreLeak(t *testing.T) {
	t.Run("caller supplied internal session marker is stripped without dropping session name", func(t *testing.T) {
		sink := tracetest.NewInMemoryExporter()
		client, err := NewClient(context.Background(), Config{WorkflowName: "defensive-strip"}, WithExporter(sink))
		if err != nil {
			t.Fatal(err)
		}
		defer client.Shutdown(context.Background())

		_, _, end := StartSpan(
			client.Context(context.Background()),
			"spoofed_internal_root",
			attrs.KindWorkflow,
			attribute.String(attrs.SessionID, "sess_real"),
			attribute.String(attrs.SessionName, "Legit Title"),
			attribute.String(internalContextSessionIDKey, "sess_spoofed"),
			attribute.String(internalContextSessionNameKey, "Legit Title"),
		)
		end()
		if err := client.Flush(context.Background()); err != nil {
			t.Fatal(err)
		}

		root := byName(sink, "spoofed_internal_root")
		assertNoInternalSessionAttrs(t, "root", root.Attributes)
		if got, ok := attrString(root.Attributes, attrs.SessionName); !ok || got != "Legit Title" {
			t.Errorf("session.name = %q (present %v), want Legit Title", got, ok)
		}
	})

	t.Run("unsampled spans never retain context session snapshots", func(t *testing.T) {
		rate := 0.0
		sink := tracetest.NewInMemoryExporter()
		client, err := NewClient(context.Background(), Config{WorkflowName: "unsampled-store", SampleRate: &rate}, WithExporter(sink))
		if err != nil {
			t.Fatal(err)
		}
		defer client.Shutdown(context.Background())

		ctx := Identify(client.Context(context.Background()), IdentifyOptions{
			SessionID:   "sess_unsampled",
			SessionName: "Dropped Title",
		})
		_, _, end := Trace(ctx, "unsampled_root")
		if got := client.runtime.contextSessions.len(); got != 0 {
			t.Fatalf("unsampled span recorded %d context session snapshots, want 0", got)
		}
		end()
		if got := client.runtime.contextSessions.len(); got != 0 {
			t.Fatalf("unsampled span left %d context session snapshots after end, want 0", got)
		}
	})

	t.Run("disabled export leaves context session store nil", func(t *testing.T) {
		client, err := NewClient(context.Background(), Config{WorkflowName: "disabled-store", DisableExport: true})
		if err != nil {
			t.Fatal(err)
		}
		defer client.Shutdown(context.Background())

		if client.runtime.contextSessions != nil {
			t.Fatal("disabled export pipeline should not allocate contextSessionStore")
		}
		ctx := Identify(client.Context(context.Background()), IdentifyOptions{
			SessionID:   "sess_disabled",
			SessionName: "Disabled Title",
		})
		_, _, end := Trace(ctx, "disabled_root")
		end()
	})
}
