package neatlogs

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/neatlogs/neatlogs-go/internal/attributes"
	internalmedia "github.com/neatlogs/neatlogs-go/internal/media"
)

// normalizingExporter wraps a SpanExporter and rewrites every span's attributes
// into the neatlogs.* namespace before delegating the actual export.
//
// Go's OTel SpanProcessor.OnEnd receives a read-only span, so attribute
// normalization cannot happen in a processor (unlike the JS/Python SDKs). We
// normalize at the exporter boundary instead, round-tripping each span through
// a tracetest.SpanStub whose attributes we can edit.
//
// This makes spans created through Neatlogs wrappers or an explicitly injected
// private tracer arrive keyed by the neatlogs.* contract.
type normalizingExporter struct {
	next trace.SpanExporter
	// What is exported in place of the provider's resource: the provider adds
	// OTEL_RESOURCE_ATTRIBUTES again, with the values buildResource left out.
	resource              *resource.Resource
	mapper                *attributes.Mapper
	mask                  MaskFunc
	delivery              *deliveryDiagnostics
	uploads               uploadAuthority
	captures              *doctorCaptureStore
	datasetCaptures       *datasetCaptureRegistry
	contextSessions       *contextSessionStore
	release               func(int)
	emitCompletionMarkers bool
	maskOnce              sync.Once
	maskSlots             chan struct{}
}

const (
	defaultMaskTimeout = 5 * time.Second
	// Mask callbacks historically ran serially on the export worker. Keep one
	// shared slot so existing stateful callbacks remain safe even when an
	// exporter is invoked concurrently.
	defaultMaskWorkers = 1
)

// Local alias keeps the mask conversion independent of tracetest naming in the
// public API while retaining the SDK's lossless read-only-span clone.
type spanStub = tracetest.SpanStub

var _ trace.SpanExporter = (*normalizingExporter)(nil)

func (e *normalizingExporter) ExportSpans(ctx context.Context, spans []trace.ReadOnlySpan) error {
	if e.release != nil {
		defer e.release(len(spans))
	}
	if err := ctx.Err(); err != nil {
		e.discardAndRecord(spans, nil)
		return newUploadFailure("prepare", contextReason(ctx), contextRetryable(ctx))
	}
	stubs := make([]spanStub, 0, len(spans))
	for _, s := range spans {
		if err := ctx.Err(); err != nil {
			e.discardAndRecord(spans, nil)
			return newUploadFailure("prepare", contextReason(ctx), contextRetryable(ctx))
		}
		if isHTTPReadOnlySpan(s) {
			internalmedia.DiscardSpan(s.SpanContext())
			e.contextSessions.delete(s.SpanContext())
			continue
		}
		stub := tracetest.SpanStubFromReadOnlySpan(s)
		if e.resource != nil {
			stub.Resource = e.resource
		}
		stub.Attributes = e.mapper.Normalize(stub.Attributes)
		stub.Attributes = e.reconcileContextSessionName(stub)
		stub.Attributes = sanitizeSessionNameAttributes(stub.Attributes)
		stub.Attributes = computeOperationalMetrics(stub, stub.Attributes)
		stubs = append(stubs, stub)
		if err := ctx.Err(); err != nil {
			e.discardAndRecord(spans, nil)
			return newUploadFailure("prepare", contextReason(ctx), contextRetryable(ctx))
		}
	}

	keep := make([]bool, len(stubs))
	for index := range keep {
		keep[index] = true
	}
	if err := ctx.Err(); err != nil {
		e.discardKeptAndRecord(stubs, keep)
		return newUploadFailure("prepare", contextReason(ctx), contextRetryable(ctx))
	}
	if e.mask != nil {
		masked := e.maskBatch(ctx, stubs)
		if err := ctx.Err(); err != nil {
			e.discardKeptAndRecord(stubs, keep)
			return newUploadFailure("prepare", contextReason(ctx), contextRetryable(ctx))
		}
		for index, result := range masked {
			if result == nil {
				keep[index] = false
				internalmedia.DiscardSpan(stubs[index].SpanContext)
				if e.delivery != nil {
					e.delivery.maskedSpanDrops.Add(1)
				}
				continue
			}
			applySpanData(&stubs[index], result)
			stubs[index].Attributes = sanitizeSessionNameAttributes(stubs[index].Attributes)
			if isHTTPSpanAttributes(
				stubs[index].Attributes,
				stubs[index].SpanKind,
				stubs[index].InstrumentationScope,
			) {
				keep[index] = false
				internalmedia.DiscardSpan(stubs[index].SpanContext)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		e.discardKeptAndRecord(stubs, keep)
		return newUploadFailure("prepare", contextReason(ctx), contextRetryable(ctx))
	}

	// After the mask: it may have replaced both.
	for index := range stubs {
		stubs[index].Attributes = exportableAttributes(stubs[index].Attributes)
		stubs[index].Resource = exportableResource(stubs[index].Resource)
	}
	confirmSourceFiles(ctx, stubs)

	// Raw typed media is retained out of band. The accepted masked clone carries
	// only opaque tokens, and this is the first point at which upload authority
	// may see the corresponding bytes.
	uploadCtx, cancelUploads := context.WithTimeout(ctx, defaultUploadTimeout)
	mediaFailureSpans := 0
	for index := range stubs {
		if keep[index] {
			if !uploadTypedMedia(uploadCtx, &stubs[index], e.uploads, e.delivery) {
				mediaFailureSpans++
			}
			if err := ctx.Err(); err != nil {
				cancelUploads()
				e.discardKeptAndRecord(stubs, keep)
				return newUploadFailure("prepare", contextReason(ctx), contextRetryable(ctx))
			}
		}
	}
	cancelUploads()

	rewritten := make([]trace.ReadOnlySpan, 0, len(stubs)*2)
	for index := range stubs {
		if keep[index] {
			if err := ctx.Err(); err != nil {
				e.recordFailure(countKept(keep))
				return newUploadFailure("prepare", contextReason(ctx), contextRetryable(ctx))
			}
			rewritten = append(rewritten, stubs[index].Snapshot())
			if e.emitCompletionMarkers && !stubs[index].Parent.IsValid() && stubs[index].Name != completionMarkerName {
				marker := completionMarkerStub(stubs[index])
				rewritten = append(rewritten, marker.Snapshot())
			}
			if err := ctx.Err(); err != nil {
				e.recordFailure(countKept(keep))
				return newUploadFailure("prepare", contextReason(ctx), contextRetryable(ctx))
			}
		}
	}
	if len(rewritten) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		e.recordFailure(len(rewritten))
		return newUploadFailure("prepare", contextReason(ctx), contextRetryable(ctx))
	}
	// Capture is allocated only for an explicit Doctor pipeline. Ordinary SDK
	// exporters leave this nil and retain no diagnostic copy of user telemetry.
	e.captures.capture(rewritten)
	if err := e.next.ExportSpans(ctx, rewritten); err != nil {
		return err
	}
	if mediaFailureSpans > 0 {
		if e.delivery != nil {
			e.delivery.spanExportFailures.Add(uint64(mediaFailureSpans))
		}
		return newUploadFailure("typed_media", "one_or_more_uploads_failed", false)
	}
	e.datasetCaptures.acknowledge(rewritten)
	return nil
}

func completionMarkerStub(root spanStub) spanStub {
	traceID := root.SpanContext.TraceID()
	rootSpanID := root.SpanContext.SpanID()
	digest := sha256.New()
	_, _ = digest.Write(traceID[:])
	_, _ = digest.Write(rootSpanID[:])
	_, _ = digest.Write([]byte(completionMarkerName))
	var markerSpanID oteltrace.SpanID
	copy(markerSpanID[:], digest.Sum(nil)[:len(markerSpanID)])
	markerContext := oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     markerSpanID,
		TraceFlags: root.SpanContext.TraceFlags(),
		TraceState: root.SpanContext.TraceState(),
	})

	markerAttributes := []attribute.KeyValue{
		attribute.Bool(completionMarkerName, true),
		attribute.Bool("neatlogs.internal", true),
		attribute.String(attributes.SpanKind, "Neatlogs.INTERNAL"),
	}
	identityKeys := map[attribute.Key]struct{}{
		attribute.Key(attributes.SessionID):          {},
		attribute.Key(attributes.SessionName):        {},
		attribute.Key(attributes.SessionParentID):    {},
		attribute.Key(attributes.SessionFeatureName): {},
		attribute.Key(attributes.SessionEntryPoint):  {},
		attribute.Key(attributes.EndUserID):          {},
		attribute.Key(attributes.EndUserMetadata):    {},
	}
	for _, item := range root.Attributes {
		if _, ok := identityKeys[item.Key]; ok {
			markerAttributes = append(markerAttributes, item)
		}
	}
	if root.Resource != nil {
		if value, ok := root.Resource.Set().Value(attributes.Tags); ok {
			markerAttributes = append(
				markerAttributes,
				attribute.String(attributes.Tags, value.AsString()),
			)
		}
	}

	return spanStub{
		Name:                 completionMarkerName,
		SpanContext:          markerContext,
		Parent:               root.SpanContext,
		SpanKind:             oteltrace.SpanKindInternal,
		StartTime:            root.EndTime,
		EndTime:              root.EndTime,
		Attributes:           markerAttributes,
		Resource:             root.Resource,
		InstrumentationScope: instrumentation.Scope{Name: "neatlogs.internal", Version: Version},
	}
}

func countKept(keep []bool) int {
	count := 0
	for _, kept := range keep {
		if kept {
			count++
		}
	}
	return count
}

func (e *normalizingExporter) discardAndRecord(spans []trace.ReadOnlySpan, stubs []spanStub) {
	for _, span := range spans {
		if span != nil {
			internalmedia.DiscardSpan(span.SpanContext())
			e.contextSessions.delete(span.SpanContext())
		}
	}
	for index := range stubs {
		internalmedia.DiscardSpan(stubs[index].SpanContext)
		e.contextSessions.delete(stubs[index].SpanContext)
	}
	e.recordFailure(len(spans) + len(stubs))
}

func (e *normalizingExporter) discardKeptAndRecord(stubs []spanStub, keep []bool) {
	count := 0
	for index := range stubs {
		if keep[index] {
			internalmedia.DiscardSpan(stubs[index].SpanContext)
			count++
		}
	}
	e.recordFailure(count)
}

func (e *normalizingExporter) recordFailure(count int) {
	if e.delivery != nil && count > 0 {
		e.delivery.spanExportFailures.Add(uint64(count))
	}
}

type maskBatchResult struct {
	index int
	data  *SpanData
	err   error
}

func (e *normalizingExporter) maskBatch(ctx context.Context, stubs []spanStub) []*SpanData {
	e.maskOnce.Do(func() { e.maskSlots = make(chan struct{}, defaultMaskWorkers) })
	maskCtx, cancel := context.WithTimeout(ctx, defaultMaskTimeout)
	defer cancel()
	results := make([]*SpanData, len(stubs))

	for index := range stubs {
		select {
		case e.maskSlots <- struct{}{}:
		case <-maskCtx.Done():
			return results
		}
		data := spanDataFrom(&stubs[index])
		completed := make(chan maskBatchResult, 1)
		go func() {
			defer func() { <-e.maskSlots }()
			masked, err := callMaskSafely(e.mask, maskCtx, data)
			completed <- maskBatchResult{index: index, data: masked, err: err}
		}()
		select {
		case result := <-completed:
			if result.err == nil {
				results[result.index] = result.data
			}
		case <-maskCtx.Done():
			return results
		}
	}
	return results
}

func callMaskSafely(mask MaskFunc, ctx context.Context, data SpanData) (masked *SpanData, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			masked = nil
			err = fmt.Errorf("mask panic: %v", recovered)
		}
	}()
	return mask(ctx, data)
}

func (e *normalizingExporter) Shutdown(ctx context.Context) error {
	e.contextSessions.clear()
	return e.next.Shutdown(ctx)
}

// reconcileContextSessionName consumes the out-of-band context session snapshot
// recorded by identityProcessor.OnStart, drops a context-inherited
// neatlogs.session.name when the root span's post-normalization
// neatlogs.session.id no longer matches the context session ID and
// neatlogs.session.name was not explicitly changed, and defensively strips any
// caller-supplied internal session markers.
func (e *normalizingExporter) reconcileContextSessionName(stub spanStub) []attribute.KeyValue {
	snap, hasSnapshot := e.contextSessions.take(stub.SpanContext)

	var (
		hasInternalMarker  bool
		hasPostSessionID   bool
		postSessionIDVal   attribute.Value
		hasPostSessionName bool
		postSessionNameVal attribute.Value
	)
	for _, kv := range stub.Attributes {
		switch string(kv.Key) {
		case internalContextSessionIDKey, internalContextSessionNameKey:
			hasInternalMarker = true
		case attributes.SessionID:
			hasPostSessionID = true
			postSessionIDVal = kv.Value
		case attributes.SessionName:
			hasPostSessionName = true
			postSessionNameVal = kv.Value
		}
	}

	dropContextSessionName := false
	if hasSnapshot && !stub.Parent.IsValid() {
		sessionIDMatches := false
		if !hasPostSessionID {
			sessionIDMatches = snap.sessionID == ""
		} else if postSessionIDVal.Type() == attribute.STRING {
			sessionIDMatches = postSessionIDVal.AsString() == snap.sessionID
		}
		if !sessionIDMatches && hasPostSessionName &&
			postSessionNameVal.Type() == attribute.STRING &&
			postSessionNameVal.AsString() == snap.sessionName {
			dropContextSessionName = true
		}
	}

	if !hasInternalMarker && !dropContextSessionName {
		return stub.Attributes
	}

	filtered := make([]attribute.KeyValue, 0, len(stub.Attributes))
	for _, kv := range stub.Attributes {
		key := string(kv.Key)
		if key == internalContextSessionIDKey || key == internalContextSessionNameKey {
			continue
		}
		if dropContextSessionName && key == attributes.SessionName {
			continue
		}
		filtered = append(filtered, kv)
	}
	return filtered
}

// sanitizeSessionNameAttributes enforces fail-open sanitization and
// deduplication of neatlogs.session.name at the exporter boundary (last value
// wins, omitted when empty or non-string) and strips any stray internal session
// markers so invalid explicit, post-start, or Mask-mutated attributes are
// handled cleanly before completion markers and OTLP export.
func sanitizeSessionNameAttributes(kvs []attribute.KeyValue) []attribute.KeyValue {
	nameCount := 0
	lastNameIdx := -1
	hasInternal := false
	for i, kv := range kvs {
		switch string(kv.Key) {
		case attributes.SessionName:
			nameCount++
			lastNameIdx = i
		case internalContextSessionIDKey, internalContextSessionNameKey:
			hasInternal = true
		}
	}
	if nameCount == 0 && !hasInternal {
		return kvs
	}

	sanitized := ""
	if lastNameIdx >= 0 {
		lastVal := kvs[lastNameIdx].Value
		if lastVal.Type() == attribute.STRING {
			sanitized = sanitizeSessionName(lastVal.AsString())
		}
		if nameCount == 1 && !hasInternal && sanitized != "" && lastVal.AsString() == sanitized {
			return kvs
		}
	}

	filtered := make([]attribute.KeyValue, 0, len(kvs))
	for i, kv := range kvs {
		switch string(kv.Key) {
		case internalContextSessionIDKey, internalContextSessionNameKey:
			continue
		case attributes.SessionName:
			if i == lastNameIdx && sanitized != "" {
				filtered = append(filtered, attribute.String(attributes.SessionName, sanitized))
			}
			continue
		}
		filtered = append(filtered, kv)
	}
	return filtered
}
