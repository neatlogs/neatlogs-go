package neatlogs

// This file is the inverse of otlpRequestForSpan. The span spool stores one
// OTLP/protobuf envelope per span, and replay needs a ReadOnlySpan back so the
// span goes through the same normalize, mask and export path as any other.

import (
	"errors"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	collectortracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

var errBadSpanEnvelope = errors.New("neatlogs: malformed spooled span envelope")

func decodeSpanEnvelope(data []byte) (sdktrace.ReadOnlySpan, error) {
	var request collectortracepb.ExportTraceServiceRequest
	if err := proto.Unmarshal(data, &request); err != nil {
		return nil, err
	}
	if len(request.ResourceSpans) != 1 || len(request.ResourceSpans[0].ScopeSpans) != 1 ||
		len(request.ResourceSpans[0].ScopeSpans[0].Spans) != 1 {
		return nil, errBadSpanEnvelope
	}
	resourceSpans := request.ResourceSpans[0]
	scopeSpans := resourceSpans.ScopeSpans[0]
	raw := scopeSpans.Spans[0]

	var traceID trace.TraceID
	var spanID trace.SpanID
	if len(raw.TraceId) != len(traceID) || len(raw.SpanId) != len(spanID) {
		return nil, errBadSpanEnvelope
	}
	copy(traceID[:], raw.TraceId)
	copy(spanID[:], raw.SpanId)
	traceState, err := trace.ParseTraceState(raw.TraceState)
	if err != nil {
		traceState = trace.TraceState{}
	}
	flags := trace.TraceFlags(raw.Flags & 0xff)
	stub := tracetest.SpanStub{
		Name: raw.Name,
		SpanContext: trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: traceID, SpanID: spanID, TraceFlags: flags, TraceState: traceState,
		}),
		SpanKind:          spanKindFromOTLP(raw.Kind),
		StartTime:         time.Unix(0, int64(raw.StartTimeUnixNano)),
		EndTime:           time.Unix(0, int64(raw.EndTimeUnixNano)),
		Attributes:        keyValuesFromOTLP(raw.Attributes),
		DroppedAttributes: int(raw.DroppedAttributesCount),
		DroppedEvents:     int(raw.DroppedEventsCount),
		DroppedLinks:      int(raw.DroppedLinksCount),
		Status:            statusFromOTLP(raw.Status),
		InstrumentationScope: instrumentation.Scope{
			Name: scopeSpans.GetScope().GetName(), Version: scopeSpans.GetScope().GetVersion(),
			SchemaURL:  scopeSpans.SchemaUrl,
			Attributes: attribute.NewSet(keyValuesFromOTLP(scopeSpans.GetScope().GetAttributes())...),
		},
		Resource: resource.NewWithAttributes(resourceSpans.SchemaUrl, keyValuesFromOTLP(resourceSpans.GetResource().GetAttributes())...),
	}
	if len(raw.ParentSpanId) == len(spanID) {
		var parentID trace.SpanID
		copy(parentID[:], raw.ParentSpanId)
		stub.Parent = trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: traceID, SpanID: parentID, TraceFlags: flags,
			Remote: raw.Flags&uint32(tracepb.SpanFlags_SPAN_FLAGS_CONTEXT_IS_REMOTE_MASK) != 0,
		})
	}
	for _, event := range raw.Events {
		stub.Events = append(stub.Events, sdktrace.Event{
			Name: event.Name, Time: time.Unix(0, int64(event.TimeUnixNano)),
			Attributes: keyValuesFromOTLP(event.Attributes), DroppedAttributeCount: int(event.DroppedAttributesCount),
		})
	}
	for _, link := range raw.Links {
		var linkTrace trace.TraceID
		var linkSpan trace.SpanID
		copy(linkTrace[:], link.TraceId)
		copy(linkSpan[:], link.SpanId)
		stub.Links = append(stub.Links, sdktrace.Link{
			SpanContext: trace.NewSpanContext(trace.SpanContextConfig{
				TraceID: linkTrace, SpanID: linkSpan, TraceFlags: trace.TraceFlags(link.Flags & 0xff),
				Remote: link.Flags&uint32(tracepb.SpanFlags_SPAN_FLAGS_CONTEXT_IS_REMOTE_MASK) != 0,
			}),
			Attributes: keyValuesFromOTLP(link.Attributes), DroppedAttributeCount: int(link.DroppedAttributesCount),
		})
	}
	return stub.Snapshot(), nil
}

func spanKindFromOTLP(kind tracepb.Span_SpanKind) trace.SpanKind {
	switch kind {
	case tracepb.Span_SPAN_KIND_INTERNAL:
		return trace.SpanKindInternal
	case tracepb.Span_SPAN_KIND_CLIENT:
		return trace.SpanKindClient
	case tracepb.Span_SPAN_KIND_SERVER:
		return trace.SpanKindServer
	case tracepb.Span_SPAN_KIND_PRODUCER:
		return trace.SpanKindProducer
	case tracepb.Span_SPAN_KIND_CONSUMER:
		return trace.SpanKindConsumer
	default:
		return trace.SpanKindUnspecified
	}
}

func statusFromOTLP(status *tracepb.Status) sdktrace.Status {
	switch status.GetCode() {
	case tracepb.Status_STATUS_CODE_OK:
		return sdktrace.Status{Code: codes.Ok}
	case tracepb.Status_STATUS_CODE_ERROR:
		return sdktrace.Status{Code: codes.Error, Description: status.GetMessage()}
	default:
		return sdktrace.Status{Code: codes.Unset}
	}
}

func keyValuesFromOTLP(values []*commonpb.KeyValue) []attribute.KeyValue {
	result := make([]attribute.KeyValue, 0, len(values))
	for _, value := range values {
		result = append(result, attribute.KeyValue{Key: attribute.Key(value.Key), Value: valueFromOTLP(value.Value)})
	}
	return result
}

func valueFromOTLP(value *commonpb.AnyValue) attribute.Value {
	switch v := value.GetValue().(type) {
	case *commonpb.AnyValue_BoolValue:
		return attribute.BoolValue(v.BoolValue)
	case *commonpb.AnyValue_IntValue:
		return attribute.Int64Value(v.IntValue)
	case *commonpb.AnyValue_DoubleValue:
		return attribute.Float64Value(v.DoubleValue)
	case *commonpb.AnyValue_StringValue:
		return attribute.StringValue(v.StringValue)
	case *commonpb.AnyValue_BytesValue:
		return attribute.ByteSliceValue(v.BytesValue)
	case *commonpb.AnyValue_ArrayValue:
		return arrayFromOTLP(v.ArrayValue.GetValues())
	default:
		return attribute.StringValue("")
	}
}

// arrayFromOTLP restores homogeneous primitive arrays to their typed slice
// form and anything else (empty, mixed, nested) to a generic slice. Both encode
// to the same OTLP array, so the exported bytes do not change either way.
func arrayFromOTLP(items []*commonpb.AnyValue) attribute.Value {
	if len(items) == 0 {
		return attribute.SliceValue()
	}
	kind := attribute.INVALID
	converted := make([]attribute.Value, len(items))
	for index, item := range items {
		converted[index] = valueFromOTLP(item)
		switch {
		case index == 0:
			kind = converted[index].Type()
		case converted[index].Type() != kind:
			kind = attribute.INVALID
		}
	}
	switch kind {
	case attribute.BOOL:
		out := make([]bool, len(converted))
		for i, v := range converted {
			out[i] = v.AsBool()
		}
		return attribute.BoolSliceValue(out)
	case attribute.INT64:
		out := make([]int64, len(converted))
		for i, v := range converted {
			out[i] = v.AsInt64()
		}
		return attribute.Int64SliceValue(out)
	case attribute.FLOAT64:
		out := make([]float64, len(converted))
		for i, v := range converted {
			out[i] = v.AsFloat64()
		}
		return attribute.Float64SliceValue(out)
	case attribute.STRING:
		out := make([]string, len(converted))
		for i, v := range converted {
			out[i] = v.AsString()
		}
		return attribute.StringSliceValue(out)
	default:
		return attribute.SliceValue(converted...)
	}
}
