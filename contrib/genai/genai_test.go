package genai

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	google "google.golang.org/genai"

	neatlogs "github.com/neatlogs/neatlogs-go"
	attrs "github.com/neatlogs/neatlogs-go/internal/attributes"
)

func TestResponseAccumulatorPreservesChoicesAndSemanticStreamEvidence(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	shutdown, err := neatlogs.Init(ctx, neatlogs.Config{WorkflowName: "genai-test"}, neatlogs.WithExporter(sink), neatlogs.WithDoctorProbe())
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(ctx)

	client, err := google.NewClient(ctx, &google.ClientConfig{
		APIKey:  "test-google-key",
		Backend: google.BackendGeminiAPI,
	})
	if err != nil {
		t.Fatal(err)
	}
	wrapper := WrapGenAI(client)
	responses := []*google.GenerateContentResponse{{Candidates: []*google.Candidate{
		{Index: 0, Content: &google.Content{Role: "model", Parts: []*google.Part{{Text: "A"}}}},
		{Index: 1, Content: &google.Content{Role: "model", Parts: []*google.Part{
			{Text: "X"},
			{FunctionCall: &google.FunctionCall{ID: "call-1", Name: "weather", Args: map[string]any{"city": "Paris"}}},
		}}},
	}}, {Candidates: []*google.Candidate{
		{Index: 0, FinishReason: google.FinishReasonStop, Content: &google.Content{Role: "model", Parts: []*google.Part{{Text: "B"}}}},
		{Index: 1, FinishReason: google.FinishReasonMaxTokens, Content: &google.Content{Role: "model", Parts: []*google.Part{
			{Text: "Y"},
			{FunctionCall: &google.FunctionCall{ID: "call-1", Name: "weather", Args: map[string]any{"unit": "C"}}},
		}}},
	}}}
	wrapper.stream = func(streamCtx context.Context, _ string, _ []*google.Content, _ *google.GenerateContentConfig) iter.Seq2[*google.GenerateContentResponse, error] {
		return func(yield func(*google.GenerateContentResponse, error) bool) {
			for _, response := range responses {
				if !yield(response, nil) {
					return
				}
			}
			_, tool, endTool := neatlogs.StartProviderSpan(streamCtx, "weather", attrs.KindTool)
			tool.SetAttributes(
				attribute.String(attrs.SpanKind, attrs.KindTool),
				attribute.String("neatlogs.tool_call.id", "call-1"),
				attribute.String("neatlogs.tool.name", "weather"),
				attribute.String("neatlogs.tool.input", `{"city":"Paris","unit":"C"}`),
				attribute.String("neatlogs.tool.output", `{"temperature":21}`),
			)
			endTool()
		}
	}
	for range wrapper.GenerateContentStream(ctx, "gemini-test", nil, nil) {
		// Consuming both responses exercises the wrapper's normal successful
		// stream finalization path rather than manually invoking its helpers.
	}
	if err := neatlogs.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	var got *tracetest.SpanStub
	for i := range sink.GetSpans() {
		candidate := sink.GetSpans()[i]
		if candidate.Name == "google_genai.models.generate_content" {
			got = &candidate
			break
		}
	}
	if got == nil {
		t.Fatal("stream span not exported")
	}
	traceID := got.SpanContext.TraceID().String()
	assertStringAttribute(t, got.Attributes, attrs.LLMOutputMessagePrefix+"0.content", "AB")
	assertStringAttribute(t, got.Attributes, attrs.LLMOutputMessagePrefix+"1.content", "XY")
	assertStringAttribute(t, got.Attributes, attrs.LLMChoicePrefix+"0.finish_reason", string(google.FinishReasonStop))
	assertStringAttribute(t, got.Attributes, attrs.LLMChoicePrefix+"1.finish_reason", string(google.FinishReasonMaxTokens))
	assertStringAttribute(t, got.Attributes, attrs.LLMToolCallPrefix+"0.id", "call-1")
	assertIntAttribute(t, got.Attributes, attrs.LLMToolCallPrefix+"0.choice_index", 1)
	assertStringAttribute(t, got.Attributes, attrs.LLMToolCallPrefix+"0.arguments", `{"city":"Paris","unit":"C"}`)
	if _, ok := findAttribute(got.Attributes, attrs.LLMToolCallPrefix+"1.name"); ok {
		t.Fatal("streamed fragments of one tool call were emitted as duplicate calls")
	}
	assertIntAttribute(t, got.Attributes, attrs.StreamChunkCount, 2)
	if value, ok := findAttribute(got.Attributes, attrs.StreamCancelled); ok && value.AsBool() {
		t.Fatal("fully consumed stream was marked cancelled")
	}
	if got.Status.Code != codes.Ok {
		t.Fatalf("completed stream status = %v, want OK", got.Status.Code)
	}
	if len(got.Events) != 2 {
		t.Fatalf("stream events = %d, want one per chunk", len(got.Events))
	}
	for index, event := range got.Events {
		if event.Name != attrs.StreamChunkEvent {
			t.Fatalf("event %d name = %q", index, event.Name)
		}
		assertIntAttribute(t, event.Attributes, attrs.StreamChunkIndex, index)
		if value, ok := findAttribute(event.Attributes, attrs.StreamChunkSummary); !ok || value.AsString() == "" {
			t.Fatalf("event %d did not preserve its semantic summary", index)
		} else if value.AsString() == "A" || value.AsString() == "X" {
			t.Fatalf("event %d contains raw chunk content", index)
		}
	}
	// This is the production GenAI accumulator -> normalizing exporter ->
	// Doctor-capture path, rather than a hand-authored DoctorEnvelope.
	doctor := neatlogs.DoctorCapturedLocalV2(ctx, neatlogs.DoctorLocalOptions{
		TraceID: traceID, RootSampleRate: 1, FlushOutcome: "success", FlushTimeout: time.Second,
	})
	if doctor.Status != neatlogs.DoctorPass || doctor.Capture == nil || doctor.Capture.SpanCount != 3 {
		t.Fatalf("GenAI wrapper output did not survive Doctor capture for trace %q: %#v spans=%#v", traceID, doctor, sink.GetSpans())
	}
	rootID, llmID, toolID, expectedChoices := "1111111111111111", "2222222222222222", "3333333333333333", 2
	expectedDigest, err := neatlogs.DoctorSemanticDigestV2(neatlogs.DoctorEnvelope{
		TraceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", RootSpanID: &rootID,
		Spans: []neatlogs.DoctorSpan{
			{SpanID: rootID, Name: "genai-test", Kind: "WORKFLOW", Status: "OK", Sampled: true, Ended: true},
			{SpanID: llmID, ParentSpanID: &rootID, Name: "google_genai.models.generate_content", Kind: "LLM", Status: "OK", Sampled: true, Ended: true,
				Choices: []map[string]any{
					{"index": 0, "message": map[string]any{"role": "assistant", "content": "AB"}, "finish_reason": string(google.FinishReasonStop)},
					{"index": 1, "message": map[string]any{"role": "assistant", "content": "XY"}, "finish_reason": string(google.FinishReasonMaxTokens)},
				}, ExpectedChoiceCount: &expectedChoices,
				ToolCalls: []map[string]any{{"id": "call-1", "name": "weather", "arguments": map[string]any{"city": "Paris", "unit": "C"}, "choice_index": int64(1), "tool_call_index": int64(0)}}, Streaming: true},
			{SpanID: toolID, ParentSpanID: &llmID, Name: "weather", Kind: "TOOL", Status: "OK", Sampled: true, Ended: true,
				ToolCall: map[string]any{"id": "call-1", "name": "weather", "arguments": map[string]any{"city": "Paris", "unit": "C"}, "result": map[string]any{"temperature": float64(21)}}},
		},
	})
	if err != nil || doctor.Capture.SemanticDigest != expectedDigest {
		t.Fatalf("GenAI semantic capture mismatch: got %s want %s err=%v", doctor.Capture.SemanticDigest, expectedDigest, err)
	}
}

func TestTypedMediaPreservesInlineDigestAndFileReference(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	shutdown, err := neatlogs.Init(ctx, neatlogs.Config{WorkflowName: "media-test"}, neatlogs.WithExporter(sink), neatlogs.WithDoctorProbe())
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(ctx)

	raw := []byte("full-image-bytes")
	content := &google.Content{Role: "user", Parts: []*google.Part{
		{Text: "inspect both"},
		{InlineData: &google.Blob{Data: raw, MIMEType: "image/png"}},
		{FileData: &google.FileData{FileURI: "gs://bucket/report.pdf", MIMEType: "application/pdf"}},
		{FileData: &google.FileData{
			FileURI:  "https://user:password@bucket.example/private.png?X-Amz-Signature=secret#fragment",
			MIMEType: "image/png",
		}},
	}}
	wrapper := &GenAIModels{provider: geminiProvider, system: geminiSystem}
	_, span, end := wrapper.startLLMSpan(ctx, "gemini-test", nil, false)
	traceID := span.SpanContext().TraceID().String()
	setInputMessages(span, []*google.Content{content}, nil)
	end()
	if err := neatlogs.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	var got *tracetest.SpanStub
	for _, candidate := range sink.GetSpans() {
		if candidate.Name == "google_genai.models.generate_content" {
			copy := candidate
			got = &copy
		}
	}
	if got == nil {
		t.Fatal("media span not exported")
	}
	digest := sha256.Sum256(raw)
	assertStringAttribute(t, got.Attributes, attrs.LLMInputMessagePrefix+"0.media.0.type", "image")
	assertStringAttribute(t, got.Attributes, attrs.LLMInputMessagePrefix+"0.media.0.sha256", fmt.Sprintf("%x", digest))
	assertIntAttribute(t, got.Attributes, attrs.LLMInputMessagePrefix+"0.media.0.byte_length", len(raw))
	assertStringAttribute(t, got.Attributes, attrs.LLMInputMessagePrefix+"0.media.1.type", "document")
	assertStringAttribute(t, got.Attributes, attrs.LLMInputMessagePrefix+"0.media.1.reference", "gs://bucket/report.pdf")
	assertStringAttribute(t, got.Attributes, attrs.LLMInputMessagePrefix+"0.media.2.reference", "https://bucket.example/private.png")
	doctor := neatlogs.DoctorCapturedLocalV2(ctx, neatlogs.DoctorLocalOptions{
		TraceID: traceID, RootSampleRate: 1, FlushOutcome: "success", FlushTimeout: time.Second,
	})
	if doctor.Status != neatlogs.DoctorPass || doctor.Capture == nil || doctor.Capture.SpanCount != 2 {
		t.Fatalf("GenAI media path did not survive Doctor capture: %#v", doctor)
	}
	rootID, llmID := "1111111111111111", "2222222222222222"
	expectedDigest, err := neatlogs.DoctorSemanticDigestV2(neatlogs.DoctorEnvelope{
		TraceID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", RootSpanID: &rootID,
		Spans: []neatlogs.DoctorSpan{
			{SpanID: rootID, Name: "media-test", Kind: "WORKFLOW", Status: "OK", Sampled: true, Ended: true},
			{SpanID: llmID, ParentSpanID: &rootID, Name: "google_genai.models.generate_content", Kind: "LLM", Status: "OK", Sampled: true, Ended: true,
				PayloadReferences: []map[string]any{{"digest": fmt.Sprintf("sha256:%x", digest), "size": len(raw), "mime_type": "image/png"}}},
		},
	})
	if err != nil || doctor.Capture.SemanticDigest != expectedDigest {
		t.Fatalf("GenAI media semantic capture mismatch: got %s want %s err=%v", doctor.Capture.SemanticDigest, expectedDigest, err)
	}
}

func TestSanitizedMediaReferenceStripsAuthorityCredentialsAndOpaquePayloads(t *testing.T) {
	tests := map[string]string{
		"//user:password@bucket.example/private.png?signature=secret#fragment": "//bucket.example/private.png",
		"data:image/png;base64,private-image-bytes":                            "data:",
		"https://bucket.example/private%zz":                                    "",
	}
	for reference, want := range tests {
		if got := sanitizedMediaReference(reference); got != want {
			t.Errorf("sanitized reference %q = %q, want %q", reference, got, want)
		}
	}
}

func TestDisabledUploadsNeverPlaceLargeMediaBytesOrTokensOnSpan(t *testing.T) {
	t.Setenv("NEATLOGS_UPLOADS_ENABLED", "false")
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	shutdown, err := neatlogs.Init(ctx, neatlogs.Config{WorkflowName: "media-disabled"}, neatlogs.WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(ctx)

	raw := []byte(strings.Repeat("disabled-private-image", 6_000))
	content := &google.Content{Role: "user", Parts: []*google.Part{{InlineData: &google.Blob{Data: raw, MIMEType: "image/png"}}}}
	_, span, end := neatlogs.StartProviderSpan(ctx, "disabled-media", attrs.KindLLM)
	setInputMessages(span, []*google.Content{content}, nil)
	end()
	if err := neatlogs.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	for _, candidate := range sink.GetSpans() {
		if candidate.Name != "disabled-media" {
			continue
		}
		prefix := attrs.LLMInputMessagePrefix + "0.media.0."
		assertStringAttribute(t, candidate.Attributes, prefix+"state", "failed")
		for _, value := range candidate.Attributes {
			if value.Value.Type() == attribute.BYTESLICE || strings.HasSuffix(string(value.Key), ".upload_token") ||
				strings.Contains(value.Value.Emit(), "disabled-private-image") {
				t.Fatalf("disabled upload retained private media: %s", value.Key)
			}
		}
		if snapshot := neatlogs.GetDeliveryDiagnostics(ctx); snapshot.TypedMediaUploadFailures != 1 {
			t.Fatalf("disabled media diagnostics = %#v", snapshot)
		}
		return
	}
	t.Fatal("disabled media span not exported")
}

func TestLargeTypedMediaUploadsOutOfBandAfterMaskedCanonicalReference(t *testing.T) {
	original := []byte(strings.Repeat("private-image", 8_000))
	originalDigest := sha256.Sum256(original)
	uploadID := "0198f1ea-70ce-7c6d-8bbc-b08a19c58280"
	referenceID := uploadID
	var uploaded []byte
	var prepare map[string]any
	var mu sync.Mutex
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/telemetry/uploads":
			if request.Header.Get("x-api-key") != "project-key" {
				t.Errorf("prepare auth = %q", request.Header.Get("x-api-key"))
			}
			var decoded map[string]any
			if err := json.NewDecoder(request.Body).Decode(&decoded); err != nil {
				t.Errorf("decode prepare: %v", err)
			}
			mu.Lock()
			prepare = decoded
			mu.Unlock()
			response.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(response).Encode(map[string]any{
				"upload_id": uploadID, "state": "prepared",
				"expires_at": time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
				"upload": map[string]any{
					"method": "PUT", "url": server.URL + "/object?signature=must-not-export",
					"headers": map[string]string{"x-upload-secret": "must-not-export"},
				},
				"reference": map[string]any{
					"id": referenceID, "purpose": "typed_media", "sha256": fmt.Sprintf("%x", originalDigest),
					"byte_length": len(original), "mime_type": "image/png", "content_encoding": "identity", "state": "prepared",
				},
			})
		case "/object":
			if request.Header.Get("x-api-key") != "" {
				t.Error("project API key leaked to object PUT")
			}
			body, err := io.ReadAll(request.Body)
			if err != nil {
				t.Errorf("read upload: %v", err)
			}
			mu.Lock()
			uploaded = body
			mu.Unlock()
			response.WriteHeader(http.StatusNoContent)
		case "/v1/telemetry/uploads/" + uploadID + "/complete":
			_ = json.NewEncoder(response).Encode(map[string]any{
				"upload_id": uploadID, "state": "ready",
				"reference": map[string]any{
					"id": referenceID, "purpose": "typed_media", "sha256": fmt.Sprintf("%x", originalDigest),
					"byte_length": len(original), "mime_type": "image/png", "content_encoding": "identity", "state": "ready",
				},
			})
		default:
			http.NotFound(response, request)
		}
	}))
	defer server.Close()
	previousTransport := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	defer func() { http.DefaultTransport = previousTransport }()

	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	shutdown, err := neatlogs.Init(ctx, neatlogs.Config{
		APIKey: "project-key", Endpoint: server.URL, WorkflowName: "media-upload-test", EnableUploads: true,
		Mask: func(_ context.Context, data neatlogs.SpanData) (*neatlogs.SpanData, error) {
			for _, value := range data.Attributes {
				if value.Value.Type() == attribute.BYTESLICE || strings.Contains(value.Value.Emit(), "private-image") {
					return nil, errors.New("raw media crossed mask boundary")
				}
			}
			return &data, nil
		},
	}, neatlogs.WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(ctx)

	content := &google.Content{Role: "user", Parts: []*google.Part{{InlineData: &google.Blob{Data: original, MIMEType: "image/png"}}}}
	_, span, end := neatlogs.StartProviderSpan(ctx, "large-media", attrs.KindLLM)
	setInputMessages(span, []*google.Content{content}, nil)
	end()
	if err := neatlogs.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotUploaded := append([]byte(nil), uploaded...)
	gotPrepare := make(map[string]any, len(prepare))
	for key, value := range prepare {
		gotPrepare[key] = value
	}
	mu.Unlock()
	if string(gotUploaded) != string(original) {
		t.Fatalf("uploaded bytes changed: got=%d want=%d", len(gotUploaded), len(original))
	}
	if gotPrepare["purpose"] != "typed_media" || gotPrepare["sha256"] != fmt.Sprintf("%x", originalDigest) || gotPrepare["payload_schema"] != "neatlogs.media.v1" {
		t.Fatalf("prepare metadata = %#v", gotPrepare)
	}
	var got *tracetest.SpanStub
	for _, candidate := range sink.GetSpans() {
		if candidate.Name == "large-media" {
			copy := candidate
			got = &copy
		}
	}
	if got == nil {
		t.Fatal("large media span not exported")
	}
	prefix := attrs.LLMInputMessagePrefix + "0.media.0."
	assertStringAttribute(t, got.Attributes, prefix+"id", referenceID)
	assertStringAttribute(t, got.Attributes, prefix+"source", "uploaded")
	assertStringAttribute(t, got.Attributes, prefix+"state", "available")
	for _, value := range got.Attributes {
		rendered := value.Value.Emit()
		if strings.HasSuffix(string(value.Key), ".upload_token") ||
			strings.Contains(rendered, "must-not-export") || strings.Contains(rendered, "private-image") ||
			strings.Contains(rendered, "nl_pending_media_") {
			t.Fatalf("telemetry leaked private upload material: %s=%s", value.Key, rendered)
		}
	}
}

func TestMissingToolCallIDGetsStableExplicitlyMarkedIdentity(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	shutdown, err := neatlogs.Init(ctx, neatlogs.Config{WorkflowName: "tool-id-test"}, neatlogs.WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(ctx)

	_, span, end := neatlogs.StartProviderSpan(ctx, "tool-id", attrs.KindLLM)
	acc := newResponseAccumulator()
	acc.add(&google.GenerateContentResponse{Candidates: []*google.Candidate{{
		Content: &google.Content{Parts: []*google.Part{{FunctionCall: &google.FunctionCall{
			Name: "lookup", Args: map[string]any{"query": "weather"},
		}}}},
	}}})
	acc.apply(span)
	end()
	if err := neatlogs.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	for _, candidate := range sink.GetSpans() {
		if candidate.Name != "tool-id" {
			continue
		}
		id, ok := findAttribute(candidate.Attributes, attrs.LLMToolCallPrefix+"0.id")
		if !ok || !strings.HasPrefix(id.AsString(), "nl_") {
			t.Fatalf("synthetic tool ID = %q, %v", id.AsString(), ok)
		}
		assertBoolAttribute(t, candidate.Attributes, attrs.LLMToolCallPrefix+"0.id_synthetic", true)
		assertIntAttribute(t, candidate.Attributes, attrs.LLMToolCallPrefix+"0.tool_call_index", 0)
		return
	}
	t.Fatal("tool span not exported")
}

func TestMissingToolCallIDsNeverMergeByPositionAlone(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	shutdown, err := neatlogs.Init(ctx, neatlogs.Config{WorkflowName: "tool-separation-test"}, neatlogs.WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(ctx)

	_, span, end := neatlogs.StartProviderSpan(ctx, "tool-separation", attrs.KindLLM)
	acc := newResponseAccumulator()
	for _, name := range []string{"first", "second"} {
		acc.add(&google.GenerateContentResponse{Candidates: []*google.Candidate{{
			Content: &google.Content{Parts: []*google.Part{{FunctionCall: &google.FunctionCall{
				Name: name, Args: map[string]any{"value": name},
			}}}},
		}}})
	}
	acc.apply(span)
	end()
	if err := neatlogs.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	for _, candidate := range sink.GetSpans() {
		if candidate.Name != "tool-separation" {
			continue
		}
		assertStringAttribute(t, candidate.Attributes, attrs.LLMToolCallPrefix+"0.name", "first")
		assertStringAttribute(t, candidate.Attributes, attrs.LLMToolCallPrefix+"1.name", "second")
		assertBoolAttribute(t, candidate.Attributes, attrs.LLMToolCallPrefix+"0.id_synthetic", true)
		assertBoolAttribute(t, candidate.Attributes, attrs.LLMToolCallPrefix+"1.id_synthetic", true)
		return
	}
	t.Fatal("tool separation span not exported")
}

func TestIDLessStreamedToolCallsMergePartialArgsByChoiceAndPosition(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	shutdown, err := neatlogs.Init(ctx, neatlogs.Config{WorkflowName: "partial-tool-test"}, neatlogs.WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(ctx)

	continued, complete := true, false
	_, span, end := neatlogs.StartProviderSpan(ctx, "partial-tools", attrs.KindLLM)
	acc := newResponseAccumulator()
	acc.add(&google.GenerateContentResponse{Candidates: []*google.Candidate{
		{Index: 0, Content: &google.Content{Parts: []*google.Part{{FunctionCall: &google.FunctionCall{
			Name: "weather", WillContinue: &continued, PartialArgs: []*google.PartialArg{
				{JsonPath: "$.location.city", StringValue: "San", WillContinue: &continued},
				{JsonPath: "$.items[0].value", StringValue: "A", WillContinue: &continued},
			},
		}}}}},
		{Index: 1, Content: &google.Content{Parts: []*google.Part{{FunctionCall: &google.FunctionCall{
			Name: "search", WillContinue: &continued, PartialArgs: []*google.PartialArg{
				{JsonPath: "$['query']", StringValue: "Par", WillContinue: &continued},
			},
		}}}}},
	}})
	acc.add(&google.GenerateContentResponse{Candidates: []*google.Candidate{
		{Index: 0, Content: &google.Content{Parts: []*google.Part{{FunctionCall: &google.FunctionCall{
			WillContinue: &complete, PartialArgs: []*google.PartialArg{
				{JsonPath: "$.location.city", StringValue: " Francisco", WillContinue: &complete},
				{JsonPath: "$.items[0].value", StringValue: "B", WillContinue: &complete},
			},
		}}}}},
		{Index: 1, Content: &google.Content{Parts: []*google.Part{{FunctionCall: &google.FunctionCall{
			WillContinue: &complete, PartialArgs: []*google.PartialArg{
				{JsonPath: "$['query']", StringValue: "is", WillContinue: &complete},
			},
		}}}}},
	}})
	acc.apply(span)
	end()
	if err := neatlogs.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	for _, candidate := range sink.GetSpans() {
		if candidate.Name != "partial-tools" {
			continue
		}
		assertStringAttribute(t, candidate.Attributes, attrs.LLMToolCallPrefix+"0.name", "weather")
		assertIntAttribute(t, candidate.Attributes, attrs.LLMToolCallPrefix+"0.choice_index", 0)
		assertStringAttribute(t, candidate.Attributes, attrs.LLMToolCallPrefix+"0.arguments",
			`{"items":[{"value":"AB"}],"location":{"city":"San Francisco"}}`)
		assertStringAttribute(t, candidate.Attributes, attrs.LLMToolCallPrefix+"1.name", "search")
		assertIntAttribute(t, candidate.Attributes, attrs.LLMToolCallPrefix+"1.choice_index", 1)
		assertStringAttribute(t, candidate.Attributes, attrs.LLMToolCallPrefix+"1.arguments", `{"query":"Paris"}`)
		if _, ok := findAttribute(candidate.Attributes, attrs.LLMToolCallPrefix+"2.name"); ok {
			t.Fatal("continued ID-less calls were emitted as duplicate tool calls")
		}
		return
	}
	t.Fatal("partial tool span not exported")
}

func TestIDLessMultiCallContinuationCompactsAfterEarlierCallCompletes(t *testing.T) {
	continued, complete := true, false
	acc := newResponseAccumulator()
	acc.add(&google.GenerateContentResponse{Candidates: []*google.Candidate{{
		Content: &google.Content{Parts: []*google.Part{
			{FunctionCall: &google.FunctionCall{Name: "first", WillContinue: &continued, PartialArgs: []*google.PartialArg{
				{JsonPath: "$.value", StringValue: "A1", WillContinue: &continued},
			}}},
			{FunctionCall: &google.FunctionCall{Name: "second", WillContinue: &continued, PartialArgs: []*google.PartialArg{
				{JsonPath: "$.value", StringValue: "B1", WillContinue: &continued},
			}}},
		}},
	}}})
	acc.add(&google.GenerateContentResponse{Candidates: []*google.Candidate{{
		Content: &google.Content{Parts: []*google.Part{
			{FunctionCall: &google.FunctionCall{WillContinue: &complete, PartialArgs: []*google.PartialArg{
				{JsonPath: "$.value", StringValue: "A2", WillContinue: &complete},
			}}},
			{FunctionCall: &google.FunctionCall{WillContinue: &continued, PartialArgs: []*google.PartialArg{
				{JsonPath: "$.value", StringValue: "B2", WillContinue: &continued},
			}}},
		}},
	}}})
	acc.add(&google.GenerateContentResponse{Candidates: []*google.Candidate{{
		Content: &google.Content{Parts: []*google.Part{{FunctionCall: &google.FunctionCall{
			WillContinue: &complete, PartialArgs: []*google.PartialArg{
				{JsonPath: "$.value", StringValue: "B3", WillContinue: &complete},
			},
		}}}},
	}}})

	choice := acc.choices[0]
	if choice == nil || len(choice.toolCalls) != 2 {
		t.Fatalf("tool calls = %#v, want exactly two logical calls", choice)
	}
	if got := mustJSON(choice.toolCalls[0].arguments); got != `{"value":"A1A2"}` {
		t.Fatalf("first arguments = %s", got)
	}
	if got := mustJSON(choice.toolCalls[1].arguments); got != `{"value":"B1B2B3"}` {
		t.Fatalf("second arguments = %s", got)
	}
	if got := len(choice.activeIDlessCalls); got != 0 {
		t.Fatalf("active calls after completion = %d, want 0", got)
	}
}

func TestInterleavedIDBearingCallsNeverMergeByActivePosition(t *testing.T) {
	continued, complete := true, false
	acc := newResponseAccumulator()
	acc.add(&google.GenerateContentResponse{Candidates: []*google.Candidate{{
		Content: &google.Content{Parts: []*google.Part{{FunctionCall: &google.FunctionCall{
			ID: "call-a", Name: "first", Args: map[string]any{"first": "A1"}, WillContinue: &continued,
		}}}},
	}}})
	choice := acc.choices[0]
	if choice == nil || len(choice.activeIDlessCalls) != 0 {
		t.Fatalf("active ID-less calls = %#v after identified call", choice)
	}
	acc.add(&google.GenerateContentResponse{Candidates: []*google.Candidate{{
		Content: &google.Content{Parts: []*google.Part{{FunctionCall: &google.FunctionCall{
			ID: "call-b", Name: "second", Args: map[string]any{"second": "B1"}, WillContinue: &complete,
		}}}},
	}}})
	acc.add(&google.GenerateContentResponse{Candidates: []*google.Candidate{{
		Content: &google.Content{Parts: []*google.Part{{FunctionCall: &google.FunctionCall{
			ID: "call-a", Args: map[string]any{"first_tail": "A2"}, WillContinue: &complete,
		}}}},
	}}})

	if choice == nil || len(choice.toolCalls) != 2 {
		t.Fatalf("tool calls = %#v, want two calls with distinct provider IDs", choice)
	}
	first := choice.toolCalls[choice.toolPositionsByID["call-a"]]
	second := choice.toolCalls[choice.toolPositionsByID["call-b"]]
	if first == nil || first.id != "call-a" || first.name != "first" ||
		mustJSON(first.arguments) != `{"first":"A1","first_tail":"A2"}` {
		t.Fatalf("first call = %#v", first)
	}
	if second == nil || second.id != "call-b" || second.name != "second" ||
		mustJSON(second.arguments) != `{"second":"B1"}` {
		t.Fatalf("second call = %#v", second)
	}
	if first == second {
		t.Fatal("different provider IDs resolved to the same accumulated call")
	}
}

func TestPartialArgJSONPathSupportsQuotedEscapesAndEmbeddedBrackets(t *testing.T) {
	call := &accumulatedToolCall{
		arguments:            make(map[string]any),
		partialContinuations: make(map[string]bool),
	}
	call.applyPartialArg(&google.PartialArg{
		JsonPath:    `$["double\"quote]"]`,
		StringValue: "double",
	})
	call.applyPartialArg(&google.PartialArg{
		JsonPath:    `$[ "array]key" ][0]['single\'quote']`,
		StringValue: "nested",
	})

	if got := mustJSON(call.arguments); got != `{"array]key":[{"single'quote":"nested"}],"double\"quote]":"double"}` {
		t.Fatalf("partial arguments = %s", got)
	}
}

func TestPartialArgJSONPathValidatesUTF16SurrogateEscapes(t *testing.T) {
	segments, ok := parseJSONPath(`$["emoji-\uD83D\uDE00"]`)
	if !ok || len(segments) != 1 || !segments[0].isKey || segments[0].key != "emoji-\U0001F600" {
		t.Fatalf("valid surrogate pair parsed as %#v, %v", segments, ok)
	}

	invalid := []string{
		`$["\uD800"]`,
		`$["\uDC00"]`,
		`$["\uD800\u0041"]`,
		`$["\uDC00\uD800"]`,
	}
	for _, path := range invalid {
		if segments, ok := parseJSONPath(path); ok {
			t.Fatalf("parseJSONPath(%q) = %#v, true; want invalid UTF-16 rejected", path, segments)
		}
	}
}

func TestPartialArgJSONPathParserIsBounded(t *testing.T) {
	tooDeep := "$" + strings.Repeat(".a", maxJSONPathSegments+1)
	invalid := []string{
		"$." + strings.Repeat("a", maxJSONPathLength),
		tooDeep,
		fmt.Sprintf("$.items[%d]", maxJSONPathArrayIndex+1),
		"$.items[01]",
		"$.items[*]",
		"$..name",
		`$["unterminated]`,
	}
	for _, path := range invalid {
		if segments, ok := parseJSONPath(path); ok {
			t.Fatalf("parseJSONPath(%q) = %#v, true; want rejected", path, segments)
		}
	}

	call := &accumulatedToolCall{
		arguments:            map[string]any{"retained": true},
		partialContinuations: make(map[string]bool),
	}
	for _, path := range invalid {
		call.applyPartialArg(&google.PartialArg{JsonPath: path, StringValue: "must-not-apply"})
	}
	if got := mustJSON(call.arguments); got != `{"retained":true}` {
		t.Fatalf("rejected selectors partially mutated arguments: %s", got)
	}
}

func TestToolDefinitionsPreserveTypeAndCompleteConfiguration(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	shutdown, err := neatlogs.Init(ctx, neatlogs.Config{WorkflowName: "tool-definition-test"}, neatlogs.WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(ctx)

	_, span, end := neatlogs.StartProviderSpan(ctx, "tool-definitions", attrs.KindLLM)
	setToolDefinitions(span, &google.GenerateContentConfig{Tools: []*google.Tool{{
		FunctionDeclarations: []*google.FunctionDeclaration{{
			Name: "lookup", Description: "Find a record",
			ParametersJsonSchema: map[string]any{"type": "object"},
			ResponseJsonSchema:   map[string]any{"description": "response-sensitive-marker"},
		}},
		GoogleSearch: &google.GoogleSearch{ExcludeDomains: []string{"private.example"}},
	}}})
	end()
	if err := neatlogs.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	for _, candidate := range sink.GetSpans() {
		if candidate.Name != "tool-definitions" {
			continue
		}
		assertStringAttribute(t, candidate.Attributes, attrs.LLMToolPrefix+"0.type", "function")
		assertStringAttribute(t, candidate.Attributes, attrs.LLMToolPrefix+"0.name", "lookup")
		assertStringAttribute(t, candidate.Attributes, attrs.LLMToolPrefix+"0.description", "Find a record")
		assertStringAttribute(t, candidate.Attributes, attrs.LLMToolPrefix+"0.input_schema", `{"type":"object"}`)
		assertStringAttribute(t, candidate.Attributes, attrs.LLMToolPrefix+"1.type", "google_search")
		for index, marker := range []string{"response-sensitive-marker", "private.example"} {
			configuration, ok := findAttribute(candidate.Attributes, attrs.LLMToolPrefix+fmt.Sprintf("%d.configuration", index))
			if !ok || !strings.Contains(configuration.AsString(), marker) {
				t.Fatalf("tool %d configuration = %q, %v; want marker %q", index, configuration.AsString(), ok, marker)
			}
		}
		for index := range 2 {
			if _, ok := findAttribute(candidate.Attributes, attrs.LLMToolPrefix+fmt.Sprintf("%d.definition", index)); ok {
				t.Fatalf("legacy unclassified definition attribute was emitted for tool %d", index)
			}
		}
		return
	}
	t.Fatal("tool definition span not exported")
}

func TestFunctionToolConfigurationUsesCanonicalSensitiveFieldsOnce(t *testing.T) {
	definitions, truncated := collectToolDefinitions(&google.GenerateContentConfig{Tools: []*google.Tool{{
		FunctionDeclarations: []*google.FunctionDeclaration{{
			Name:        "lookup-sensitive-marker",
			Description: "description-sensitive-marker",
			ParametersJsonSchema: map[string]any{
				"type":        "object",
				"description": "schema-sensitive-marker",
			},
		}},
	}}})
	if truncated != 0 || len(definitions) != 1 {
		t.Fatalf("definitions, truncated = %#v, %d; want one definition", definitions, truncated)
	}
	definition := definitions[0]
	if definition.name != "lookup-sensitive-marker" || definition.description != "description-sensitive-marker" {
		t.Fatalf("canonical name/description = %q/%q", definition.name, definition.description)
	}
	if !strings.Contains(definition.inputSchema, "schema-sensitive-marker") {
		t.Fatalf("canonical input schema = %s", definition.inputSchema)
	}
	for _, duplicate := range []string{
		"lookup-sensitive-marker", "description-sensitive-marker", "schema-sensitive-marker",
	} {
		if strings.Contains(definition.configurationJSON, duplicate) {
			t.Fatalf("configuration duplicates canonical sensitive field %q: %s", duplicate, definition.configurationJSON)
		}
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(definition.configurationJSON), &metadata); err != nil {
		t.Fatal(err)
	}
	for _, duplicateKey := range []string{"name", "description", "parameters", "parametersJsonSchema"} {
		if _, exists := metadata[duplicateKey]; exists {
			t.Fatalf("configuration contains duplicate key %q: %s", duplicateKey, definition.configurationJSON)
		}
	}
}

func TestToolDefinitionsExcludeAllProviderAuthenticationShapes(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	shutdown, err := neatlogs.Init(ctx, neatlogs.Config{WorkflowName: "safe-tool-test"}, neatlogs.WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(ctx)

	config := &google.GenerateContentConfig{Tools: []*google.Tool{{
		Retrieval: &google.Retrieval{ExternalAPI: &google.ExternalAPI{
			Endpoint: "https://url-user:url-password@example.com/search?access_token=url-token#fragment",
			APIAuth: &google.APIAuth{APIKeyConfig: &google.APIAuthAPIKeyConfig{
				APIKeySecretVersion: "deprecated-secret-ref", APIKeyString: "deprecated-api-key",
			}},
			AuthConfig: &google.AuthConfig{
				APIKey:              "direct-api-key",
				APIKeyConfig:        &google.APIKeyConfig{APIKeySecret: "api-key-secret-ref", APIKeyString: "nested-api-key"},
				HTTPBasicAuthConfig: &google.AuthConfigHTTPBasicAuthConfig{CredentialSecret: "basic-secret-ref"},
				OauthConfig:         &google.AuthConfigOauthConfig{AccessToken: "oauth-access-token", ServiceAccount: "oauth-service-account"},
				OidcConfig:          &google.AuthConfigOidcConfig{IDToken: "oidc-id-token", ServiceAccount: "oidc-service-account"},
			},
		}},
		GoogleMaps: &google.GoogleMaps{AuthConfig: &google.AuthConfig{
			APIKey:      "maps-api-key",
			OauthConfig: &google.AuthConfigOauthConfig{AccessToken: "maps-oauth-token"},
		}},
		ParallelAISearch: &google.ToolParallelAISearch{
			APIKey: "parallel-api-key", CustomConfigs: map[string]any{"authorization": "custom-bearer-token"},
		},
		MCPServers: []*google.MCPServer{{Name: "safe-server", StreamableHTTPTransport: &google.StreamableHTTPTransport{
			URL:     "https://mcp-user:mcp-password@example.com/mcp?token=mcp-query-token",
			Headers: map[string]string{"Authorization": "Bearer mcp-header-token", "Cookie": "session=mcp-cookie"},
			Timeout: 2 * time.Second,
		}}},
	}}}

	_, span, end := neatlogs.StartProviderSpan(ctx, "safe-tools", attrs.KindLLM)
	setToolDefinitions(span, config)
	end()
	if err := neatlogs.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	for _, candidate := range sink.GetSpans() {
		if candidate.Name != "safe-tools" {
			continue
		}
		var telemetry strings.Builder
		for _, value := range candidate.Attributes {
			telemetry.WriteString(value.Value.Emit())
		}
		captured := telemetry.String()
		for _, secret := range []string{
			"url-user", "url-password", "url-token", "deprecated-secret-ref", "deprecated-api-key",
			"direct-api-key", "api-key-secret-ref", "nested-api-key", "basic-secret-ref",
			"oauth-access-token", "oauth-service-account", "oidc-id-token", "oidc-service-account",
			"maps-api-key", "maps-oauth-token", "parallel-api-key", "custom-bearer-token",
			"mcp-user", "mcp-password", "mcp-query-token", "mcp-header-token", "mcp-cookie",
		} {
			if strings.Contains(captured, secret) {
				t.Fatalf("tool telemetry leaked %q: %s", secret, captured)
			}
		}
		if !strings.Contains(captured, "https://example.com/search") ||
			!strings.Contains(captured, "https://example.com/mcp") || !strings.Contains(captured, "safe-server") {
			t.Fatalf("safe tool configuration was not retained: %s", captured)
		}
		return
	}
	t.Fatal("safe tool span not exported")
}

func TestToolDefinitionCapPreservesResponseAndUsageUnderDefaultAttributeLimit(t *testing.T) {
	limits := sdktrace.NewSpanLimits()
	limits.AttributeCountLimit = 128
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithRawSpanLimits(limits),
		sdktrace.WithSpanProcessor(recorder),
	)
	_, span := provider.Tracer("tool-budget-test").Start(context.Background(), "tool-budget")

	declarations := make([]*google.FunctionDeclaration, 0, 32)
	for index := range 32 {
		declarations = append(declarations, &google.FunctionDeclaration{
			Name: fmt.Sprintf("tool_%d", index), Description: "described tool",
			ParametersJsonSchema: map[string]any{"type": "object"},
		})
	}
	config := &google.GenerateContentConfig{Tools: []*google.Tool{{FunctionDeclarations: declarations}}}
	finalizeResponse(span, &google.GenerateContentResponse{
		ResponseID: "response-kept",
		Candidates: []*google.Candidate{{Index: 0, FinishReason: google.FinishReasonStop,
			Content: &google.Content{Parts: []*google.Part{{Text: "authoritative output"}}}}},
		UsageMetadata: &google.GenerateContentResponseUsageMetadata{
			PromptTokenCount: 11, CandidatesTokenCount: 7, TotalTokenCount: 18,
		},
	})
	setToolDefinitions(span, config)
	span.End()

	ended := recorder.Ended()
	if len(ended) != 1 {
		t.Fatalf("ended spans = %d, want 1", len(ended))
	}
	got := ended[0]
	assertStringAttribute(t, got.Attributes(), attrs.LLMOutputMessagePrefix+"0.content", "authoritative output")
	assertStringAttribute(t, got.Attributes(), attrs.LLMResponseID, "response-kept")
	assertIntAttribute(t, got.Attributes(), attrs.LLMTokenPrompt, 11)
	assertIntAttribute(t, got.Attributes(), attrs.LLMTokenCompletion, 7)
	assertIntAttribute(t, got.Attributes(), attrs.LLMTokenTotal, 18)
	assertIntAttribute(t, got.Attributes(), attrs.LLMToolsTruncated, len(declarations)-maxCapturedToolDefinitions)
	if _, ok := findAttribute(got.Attributes(), attrs.LLMToolPrefix+fmt.Sprintf("%d.type", maxCapturedToolDefinitions)); ok {
		t.Fatal("tool definition capture exceeded its configured cap")
	}
}

func TestStreamContextCancellationIsUnsetBeforeFirstResponseAndMidStream(t *testing.T) {
	for _, test := range []struct {
		name        string
		beforeFirst bool
	}{
		{name: "before_first_response", beforeFirst: true},
		{name: "mid_stream", beforeFirst: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			baseCtx := context.Background()
			ctx, cancel := context.WithCancel(baseCtx)
			sink := tracetest.NewInMemoryExporter()
			shutdown, err := neatlogs.Init(baseCtx, neatlogs.Config{WorkflowName: test.name}, neatlogs.WithExporter(sink))
			if err != nil {
				t.Fatal(err)
			}
			defer shutdown(baseCtx)

			models := &GenAIModels{
				provider: geminiProvider,
				system:   geminiSystem,
				stream: func(streamCtx context.Context, _ string, _ []*google.Content, _ *google.GenerateContentConfig) iter.Seq2[*google.GenerateContentResponse, error] {
					return func(yield func(*google.GenerateContentResponse, error) bool) {
						if test.beforeFirst {
							cancel()
							yield(nil, streamCtx.Err())
							return
						}
						if !yield(&google.GenerateContentResponse{Candidates: []*google.Candidate{{
							Content: &google.Content{Parts: []*google.Part{{Text: "partial"}}},
						}}}, nil) {
							return
						}
						cancel()
						yield(nil, streamCtx.Err())
					}
				},
			}

			var streamErr error
			for _, err := range models.GenerateContentStream(ctx, "gemini", nil, nil) {
				streamErr = err
			}
			if !errors.Is(streamErr, context.Canceled) {
				t.Fatalf("stream error = %v, want context.Canceled", streamErr)
			}
			if err := neatlogs.Flush(baseCtx); err != nil {
				t.Fatal(err)
			}
			for _, got := range sink.GetSpans() {
				if got.Name != "google_genai.models.generate_content" {
					continue
				}
				assertBoolAttribute(t, got.Attributes, attrs.StreamCancelled, true)
				if got.Status.Code != codes.Unset {
					t.Fatalf("cancelled stream status = %v, want UNSET", got.Status.Code)
				}
				return
			}
			t.Fatal("cancelled stream span not exported")
		})
	}
}

func TestGenerateContentStreamIsLazyUntilFirstConsumption(t *testing.T) {
	ctx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	shutdown, err := neatlogs.Init(ctx, neatlogs.Config{WorkflowName: "lazy-stream"}, neatlogs.WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(ctx)

	streamCalls := 0
	models := &GenAIModels{
		provider: geminiProvider,
		system:   geminiSystem,
		stream: func(context.Context, string, []*google.Content, *google.GenerateContentConfig) iter.Seq2[*google.GenerateContentResponse, error] {
			streamCalls++
			return func(yield func(*google.GenerateContentResponse, error) bool) {
				yield(&google.GenerateContentResponse{Candidates: []*google.Candidate{{
					Index: 0, Content: &google.Content{Parts: []*google.Part{{Text: "done"}}},
				}}}, nil)
			}
		},
	}

	sequence := models.GenerateContentStream(ctx, "gemini", nil, nil)
	if streamCalls != 0 {
		t.Fatalf("underlying stream started %d times before consumption", streamCalls)
	}
	if err := neatlogs.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if got := len(sink.GetSpans()); got != 0 {
		t.Fatalf("never-consumed stream exported %d spans", got)
	}

	for _, streamErr := range sequence {
		if streamErr != nil {
			t.Fatal(streamErr)
		}
	}
	if streamCalls != 1 {
		t.Fatalf("underlying stream started %d times after consumption", streamCalls)
	}
	if err := neatlogs.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, span := range sink.GetSpans() {
		if span.Name == "google_genai.models.generate_content" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("consumed stream did not export its LLM span")
	}
}

type fakeStream = func(context.Context, string, []*google.Content, *google.GenerateContentConfig) iter.Seq2[*google.GenerateContentResponse, error]

func textChunk(text string, finish google.FinishReason) *google.GenerateContentResponse {
	return &google.GenerateContentResponse{Candidates: []*google.Candidate{{
		FinishReason: finish,
		Content:      &google.Content{Role: "model", Parts: []*google.Part{{Text: text}}},
	}}}
}

// exportedStreamSpan runs one wrapped stream against a fake provider stream and
// returns the LLM span it exported.
func exportedStreamSpan(
	t *testing.T,
	ctx context.Context,
	stream fakeStream,
	consume func(iter.Seq2[*google.GenerateContentResponse, error]),
) tracetest.SpanStub {
	t.Helper()
	baseCtx := context.Background()
	sink := tracetest.NewInMemoryExporter()
	shutdown, err := neatlogs.Init(baseCtx, neatlogs.Config{WorkflowName: "stream-status"}, neatlogs.WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer shutdown(baseCtx)

	models := &GenAIModels{provider: geminiProvider, system: geminiSystem, stream: stream}
	consume(models.GenerateContentStream(ctx, "gemini", nil, nil))
	if err := neatlogs.Flush(baseCtx); err != nil {
		t.Fatal(err)
	}
	for _, got := range sink.GetSpans() {
		if got.Name == "google_genai.models.generate_content" {
			return got
		}
	}
	t.Fatal("stream span not exported")
	return tracetest.SpanStub{}
}

func drain(sequence iter.Seq2[*google.GenerateContentResponse, error]) {
	for range sequence {
	}
}

func assertAttributeAbsent(t *testing.T, values []attribute.KeyValue, key string) {
	t.Helper()
	if value, ok := findAttribute(values, key); ok {
		t.Fatalf("attribute %s = %v, want it absent", key, value.AsInterface())
	}
}

func assertExceptionRecorded(t *testing.T, span tracetest.SpanStub) {
	t.Helper()
	for _, event := range span.Events {
		if event.Name == "exception" {
			return
		}
	}
	t.Fatalf("no exception event recorded on %q: %v", span.Name, span.Events)
}

func TestStreamFailureIsErrorAndKeepsPartialOutput(t *testing.T) {
	for _, test := range []struct {
		name string
		// fail ends the fake stream after its first chunk; it returns the
		// error the provider yields, or nil when the stream just stops.
		fail func(streamCtx context.Context) error
		// timeout bounds the caller context; zero means no deadline.
		timeout time.Duration
	}{
		{name: "provider_error", fail: func(context.Context) error { return errors.New("connection reset by peer") }},
		{name: "deadline_error", fail: func(context.Context) error {
			return fmt.Errorf("read response body: %w", context.DeadlineExceeded)
		}},
		{name: "deadline_swallowed_by_provider", timeout: 20 * time.Millisecond, fail: func(streamCtx context.Context) error {
			<-streamCtx.Done()
			return nil
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			if test.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, test.timeout)
				defer cancel()
			}
			got := exportedStreamSpan(t, ctx, func(streamCtx context.Context, _ string, _ []*google.Content, _ *google.GenerateContentConfig) iter.Seq2[*google.GenerateContentResponse, error] {
				return func(yield func(*google.GenerateContentResponse, error) bool) {
					if !yield(textChunk("partial", ""), nil) {
						return
					}
					if err := test.fail(streamCtx); err != nil {
						yield(nil, err)
					}
				}
			}, drain)

			if got.Status.Code != codes.Error {
				t.Fatalf("failed stream status = %v, want ERROR", got.Status.Code)
			}
			assertExceptionRecorded(t, got)
			assertAttributeAbsent(t, got.Attributes, attrs.StreamCancelled)
			assertStringAttribute(t, got.Attributes, attrs.LLMOutputMessagePrefix+"0.content", "partial")
			assertIntAttribute(t, got.Attributes, attrs.StreamChunkCount, 1)
		})
	}
}

func TestStreamStoppedByCallerIsCancelledNotError(t *testing.T) {
	got := exportedStreamSpan(t, context.Background(), func(context.Context, string, []*google.Content, *google.GenerateContentConfig) iter.Seq2[*google.GenerateContentResponse, error] {
		return func(yield func(*google.GenerateContentResponse, error) bool) {
			if !yield(textChunk("partial", ""), nil) {
				return
			}
			t.Error("stream continued after the caller stopped")
		}
	}, func(sequence iter.Seq2[*google.GenerateContentResponse, error]) {
		for range sequence {
			break
		}
	})

	if got.Status.Code != codes.Unset {
		t.Fatalf("stopped stream status = %v, want UNSET", got.Status.Code)
	}
	assertBoolAttribute(t, got.Attributes, attrs.StreamCancelled, true)
	assertAttributeAbsent(t, got.Attributes, streamIncomplete)
	assertStringAttribute(t, got.Attributes, attrs.LLMOutputMessagePrefix+"0.content", "partial")
}

func TestStreamWithoutFinishReasonIsIncompleteNotOK(t *testing.T) {
	for _, test := range []struct {
		name   string
		chunks []*google.GenerateContentResponse
	}{
		{name: "chunks_then_silence", chunks: []*google.GenerateContentResponse{textChunk("partial", "")}},
		{name: "no_chunks"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := exportedStreamSpan(t, context.Background(), func(context.Context, string, []*google.Content, *google.GenerateContentConfig) iter.Seq2[*google.GenerateContentResponse, error] {
				return func(yield func(*google.GenerateContentResponse, error) bool) {
					for _, chunk := range test.chunks {
						if !yield(chunk, nil) {
							return
						}
					}
				}
			}, drain)

			if got.Status.Code != codes.Unset {
				t.Fatalf("incomplete stream status = %v, want UNSET", got.Status.Code)
			}
			assertBoolAttribute(t, got.Attributes, streamIncomplete, true)
			assertAttributeAbsent(t, got.Attributes, attrs.StreamCancelled)
			if len(test.chunks) > 0 {
				assertStringAttribute(t, got.Attributes, attrs.LLMOutputMessagePrefix+"0.content", "partial")
			}
		})
	}
}

func TestFinishedStreamIsOKEvenWhenDeadlinePassesAfterwards(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	got := exportedStreamSpan(t, ctx, func(streamCtx context.Context, _ string, _ []*google.Content, _ *google.GenerateContentConfig) iter.Seq2[*google.GenerateContentResponse, error] {
		return func(yield func(*google.GenerateContentResponse, error) bool) {
			if !yield(textChunk("done", google.FinishReasonStop), nil) {
				return
			}
			<-streamCtx.Done()
		}
	}, drain)

	if got.Status.Code != codes.Ok {
		t.Fatalf("finished stream status = %v, want OK", got.Status.Code)
	}
	assertAttributeAbsent(t, got.Attributes, streamIncomplete)
	assertAttributeAbsent(t, got.Attributes, attrs.StreamCancelled)
}

func TestBlockedPromptStreamIsError(t *testing.T) {
	blocked := &google.GenerateContentResponse{PromptFeedback: &google.GenerateContentResponsePromptFeedback{
		BlockReason:        google.BlockedReasonSafety,
		BlockReasonMessage: "prompt violates the safety policy",
	}}
	for _, test := range []struct {
		name    string
		consume func(iter.Seq2[*google.GenerateContentResponse, error])
	}{
		{name: "drained", consume: drain},
		{name: "caller_stops_on_the_block", consume: func(sequence iter.Seq2[*google.GenerateContentResponse, error]) {
			for range sequence {
				break
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := exportedStreamSpan(t, context.Background(), func(context.Context, string, []*google.Content, *google.GenerateContentConfig) iter.Seq2[*google.GenerateContentResponse, error] {
				return func(yield func(*google.GenerateContentResponse, error) bool) {
					yield(blocked, nil)
				}
			}, test.consume)

			if got.Status.Code != codes.Error {
				t.Fatalf("blocked prompt status = %v, want ERROR", got.Status.Code)
			}
			if want := "prompt blocked: SAFETY: prompt violates the safety policy"; got.Status.Description != want {
				t.Fatalf("status message = %q, want %q", got.Status.Description, want)
			}
			assertExceptionRecorded(t, got)
			assertStringAttribute(t, got.Attributes, attrs.LLMFinishReason, string(google.BlockedReasonSafety))
			assertAttributeAbsent(t, got.Attributes, attrs.StreamCancelled)
			assertAttributeAbsent(t, got.Attributes, streamIncomplete)
		})
	}
}

func TestBlockingFinishReasonWithContentIsNotAnError(t *testing.T) {
	got := exportedStreamSpan(t, context.Background(), func(context.Context, string, []*google.Content, *google.GenerateContentConfig) iter.Seq2[*google.GenerateContentResponse, error] {
		return func(yield func(*google.GenerateContentResponse, error) bool) {
			yield(textChunk("partial answer", google.FinishReasonSafety), nil)
		}
	}, drain)

	if got.Status.Code != codes.Ok {
		t.Fatalf("status = %v, want OK", got.Status.Code)
	}
	assertStringAttribute(t, got.Attributes, attrs.LLMFinishReason, string(google.FinishReasonSafety))
	assertStringAttribute(t, got.Attributes, attrs.LLMOutputMessagePrefix+"0.content", "partial answer")
}

// The two tests below drive the real genai client against a local server, so
// they cover what the pinned provider SDK actually hands the wrapper.

func localGenAIModels(t *testing.T, handler http.HandlerFunc) (*GenAIModels, *tracetest.InMemoryExporter) {
	t.Helper()
	ctx := context.Background()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	sink := tracetest.NewInMemoryExporter()
	shutdown, err := neatlogs.Init(ctx, neatlogs.Config{WorkflowName: "local-genai"}, neatlogs.WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = shutdown(ctx) })
	client, err := google.NewClient(ctx, &google.ClientConfig{
		APIKey:      "test-google-key",
		Backend:     google.BackendGeminiAPI,
		HTTPOptions: google.HTTPOptions{BaseURL: server.URL},
	})
	if err != nil {
		t.Fatal(err)
	}
	return WrapGenAI(client), sink
}

func exportedLLMSpan(t *testing.T, sink *tracetest.InMemoryExporter) tracetest.SpanStub {
	t.Helper()
	if err := neatlogs.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, got := range sink.GetSpans() {
		if got.Name == "google_genai.models.generate_content" {
			return got
		}
	}
	t.Fatal("LLM span not exported")
	return tracetest.SpanStub{}
}

func TestBlockedPromptResponseIsError(t *testing.T) {
	models, sink := localGenAIModels(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"promptFeedback":{"blockReason":"SAFETY"}}`)
	})
	contents := []*google.Content{google.NewContentFromText("hello", google.RoleUser)}
	if _, err := models.GenerateContent(context.Background(), "gemini-test", contents, nil); err != nil {
		t.Fatalf("a blocked prompt is a response, not a Go error: %v", err)
	}

	got := exportedLLMSpan(t, sink)
	if got.Status.Code != codes.Error {
		t.Fatalf("blocked prompt status = %v, want ERROR", got.Status.Code)
	}
	if want := "prompt blocked: SAFETY"; got.Status.Description != want {
		t.Fatalf("status message = %q, want %q", got.Status.Description, want)
	}
	assertExceptionRecorded(t, got)
	assertStringAttribute(t, got.Attributes, attrs.LLMFinishReason, string(google.BlockedReasonSafety))
}

func TestStreamCutByTheServerIsNeverOK(t *testing.T) {
	models, sink := localGenAIModels(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"partial"}]}}]}`+"\n\n")
		w.(http.Flusher).Flush()
		// Drop the connection before the provider sends a finish reason.
		panic(http.ErrAbortHandler)
	})
	contents := []*google.Content{google.NewContentFromText("hello", google.RoleUser)}
	var text strings.Builder
	for response, err := range models.GenerateContentStream(context.Background(), "gemini-test", contents, nil) {
		if err != nil {
			break
		}
		text.WriteString(response.Text())
	}
	if text.String() != "partial" {
		t.Fatalf("received text = %q, want the chunk sent before the cut", text.String())
	}

	got := exportedLLMSpan(t, sink)
	// Provider SDK releases differ: older ones end the stream silently, newer
	// ones yield the read error. Neither may be recorded as a success.
	switch got.Status.Code {
	case codes.Error:
		assertExceptionRecorded(t, got)
	case codes.Unset:
		assertBoolAttribute(t, got.Attributes, streamIncomplete, true)
	default:
		t.Fatalf("cut stream status = %v, want ERROR or UNSET", got.Status.Code)
	}
	assertAttributeAbsent(t, got.Attributes, attrs.StreamCancelled)
	assertStringAttribute(t, got.Attributes, attrs.LLMOutputMessagePrefix+"0.content", "partial")
}

func findAttribute(values []attribute.KeyValue, key string) (attribute.Value, bool) {
	for _, value := range values {
		if string(value.Key) == key {
			return value.Value, true
		}
	}
	return attribute.Value{}, false
}

func assertStringAttribute(t *testing.T, values []attribute.KeyValue, key, want string) {
	t.Helper()
	value, ok := findAttribute(values, key)
	if !ok || value.AsString() != want {
		t.Fatalf("attribute %s = %q, %v; want %q", key, value.AsString(), ok, want)
	}
}

func assertIntAttribute(t *testing.T, values []attribute.KeyValue, key string, want int) {
	t.Helper()
	value, ok := findAttribute(values, key)
	if !ok || value.AsInt64() != int64(want) {
		t.Fatalf("attribute %s = %d, %v; want %d", key, value.AsInt64(), ok, want)
	}
}

func assertBoolAttribute(t *testing.T, values []attribute.KeyValue, key string, want bool) {
	t.Helper()
	value, ok := findAttribute(values, key)
	if !ok || value.AsBool() != want {
		t.Fatalf("attribute %s = %v, %v; want %v", key, value.AsBool(), ok, want)
	}
}

// A conversation whose input history exceeds the raised 10k attribute budget
// must not evict the authoritative response and usage attributes written at
// span end. Reproduces neatlogs-go#22's follow-up case: input messages are
// written first, so without an input budget they consume the whole span
// budget and the token counts silently disappear.
func TestInputMessageBudgetPreservesResponseAndUsage(t *testing.T) {
	limits := sdktrace.NewSpanLimits()
	limits.AttributeCountLimit = 10_000 // matches defaultMaxSpanAttributes in the root module
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithRawSpanLimits(limits),
		sdktrace.WithSpanProcessor(recorder),
	)
	_, span := provider.Tracer("input-budget-test").Start(context.Background(), "input-budget")

	const messages = 6000 // 2 attrs each: 12000 input attrs alone, over the 10k budget
	contents := make([]*google.Content, 0, messages)
	for index := 0; index < messages; index++ {
		contents = append(contents, &google.Content{Role: "user",
			Parts: []*google.Part{{Text: fmt.Sprintf("history message %d", index)}}})
	}
	setInputMessages(span, contents, nil)
	finalizeResponse(span, &google.GenerateContentResponse{
		ResponseID: "response-kept",
		Candidates: []*google.Candidate{{Index: 0, FinishReason: google.FinishReasonStop,
			Content: &google.Content{Parts: []*google.Part{{Text: "authoritative output"}}}}},
		UsageMetadata: &google.GenerateContentResponseUsageMetadata{
			PromptTokenCount: 11, CandidatesTokenCount: 7, TotalTokenCount: 18,
		},
	})
	span.End()

	ended := recorder.Ended()
	if len(ended) != 1 {
		t.Fatalf("ended spans = %d, want 1", len(ended))
	}
	got := ended[0]
	assertStringAttribute(t, got.Attributes(), attrs.LLMOutputMessagePrefix+"0.content", "authoritative output")
	assertStringAttribute(t, got.Attributes(), attrs.LLMResponseID, "response-kept")
	assertIntAttribute(t, got.Attributes(), attrs.LLMTokenPrompt, 11)
	assertIntAttribute(t, got.Attributes(), attrs.LLMTokenCompletion, 7)
	assertIntAttribute(t, got.Attributes(), attrs.LLMTokenTotal, 18)
	kept := tailKept(t, got.Attributes())
	assertIntAttribute(t, got.Attributes(), attrs.LLMInputMessagesTruncated, messages-kept)
	// The most recent message (the current prompt) must always survive.
	assertStringAttribute(t, got.Attributes(), attrs.LLMInputMessagePrefix+fmt.Sprintf("%d.content", kept-1), fmt.Sprintf("history message %d", messages-1))
	if got.DroppedAttributes() != 0 {
		t.Fatalf("DroppedAttributes = %d, want 0: authoritative attributes must fit the raised budget", got.DroppedAttributes())
	}
}

// Short conversations keep every message and record no truncation.
func TestInputMessageBudgetKeepsShortConversationsWhole(t *testing.T) {
	limits := sdktrace.NewSpanLimits()
	limits.AttributeCountLimit = 10_000 // matches defaultMaxSpanAttributes in the root module
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithRawSpanLimits(limits),
		sdktrace.WithSpanProcessor(recorder),
	)
	_, span := provider.Tracer("input-budget-short").Start(context.Background(), "input-budget-short")

	contents := []*google.Content{
		{Role: "user", Parts: []*google.Part{{Text: "first"}}},
		{Role: "model", Parts: []*google.Part{{Text: "second"}}},
		{Role: "user", Parts: []*google.Part{{Text: "third"}}},
	}
	setInputMessages(span, contents, nil)
	span.End()

	ended := recorder.Ended()
	if len(ended) != 1 {
		t.Fatalf("ended spans = %d, want 1", len(ended))
	}
	got := ended[0]
	assertStringAttribute(t, got.Attributes(), attrs.LLMInputMessagePrefix+"0.content", "first")
	assertStringAttribute(t, got.Attributes(), attrs.LLMInputMessagePrefix+"2.content", "third")
	if _, ok := findAttribute(got.Attributes(), attrs.LLMInputMessagesTruncated); ok {
		t.Fatal("short conversation must not record truncated input messages")
	}
}

func tailKept(t *testing.T, values []attribute.KeyValue) int {
	t.Helper()
	kept := 0
	for {
		if _, ok := findAttribute(values, attrs.LLMInputMessagePrefix+fmt.Sprintf("%d.content", kept)); ok {
			kept++
			continue
		}
		return kept
	}
}
