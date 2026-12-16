package neatlogs

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	internalmedia "github.com/neatlogs/neatlogs-go/internal/media"
)

// DeliveryDiagnosticsSnapshot reports bounded-queue, privacy, and final-export
// loss for one private Neatlogs pipeline.
type DeliveryDiagnosticsSnapshot struct {
	SpanQueueDrops           uint64                   `json:"span_queue_drops"`
	SpanQueueByteDrops       uint64                   `json:"span_queue_byte_drops"`
	SpanExportFailures       uint64                   `json:"span_export_failures"`
	SpanSpooled              uint64                   `json:"span_spooled"`
	SpanSpoolReplayed        uint64                   `json:"span_spool_replayed"`
	SpanSpoolPending         uint64                   `json:"span_spool_pending"`
	SpanSpoolDrops           uint64                   `json:"span_spool_drops"`
	SpanSpoolCorrupt         uint64                   `json:"span_spool_corrupt"`
	MaskedSpanDrops          uint64                   `json:"masked_span_drops"`
	UploadAuthorityAvailable bool                     `json:"upload_authority_available"`
	TypedMediaUploads        uint64                   `json:"typed_media_uploads"`
	TypedMediaUploadFailures uint64                   `json:"typed_media_upload_failures"`
	OTLPOverflowUploads      uint64                   `json:"otlp_overflow_uploads"`
	OTLPOverflowFailures     uint64                   `json:"otlp_overflow_failures"`
	OTLPOverflowUnavailable  uint64                   `json:"otlp_overflow_unavailable"`
	LastUploadFailure        *UploadFailureDiagnostic `json:"last_upload_failure,omitempty"`
}

// UploadFailureDiagnostic is a secret-free report of the most recent upload
// failure. It deliberately cannot contain a signed URL, upload headers, API
// key, response body, or payload content.
type UploadFailureDiagnostic struct {
	Stage      string `json:"stage"`
	ReasonCode string `json:"reason_code"`
	Retryable  bool   `json:"retryable"`
}

type deliveryDiagnostics struct {
	spanQueueDrops           atomic.Uint64
	spanQueueByteDrops       atomic.Uint64
	spanExportFailures       atomic.Uint64
	spanSpooled              atomic.Uint64
	spanSpoolReplayed        atomic.Uint64
	spanSpoolDrops           atomic.Uint64
	spanSpoolCorrupt         atomic.Uint64
	spoolPending             func() uint64
	maskedSpanDrops          atomic.Uint64
	uploadAuthorityAvailable atomic.Bool
	typedMediaUploads        atomic.Uint64
	typedMediaUploadFailures atomic.Uint64
	otlpOverflowUploads      atomic.Uint64
	otlpOverflowFailures     atomic.Uint64
	otlpOverflowUnavailable  atomic.Uint64
	lastUploadFailure        atomic.Pointer[UploadFailureDiagnostic]
}

func (d *deliveryDiagnostics) snapshot() DeliveryDiagnosticsSnapshot {
	if d == nil {
		return DeliveryDiagnosticsSnapshot{}
	}
	var spoolPending uint64
	if d.spoolPending != nil {
		spoolPending = d.spoolPending()
	}
	return DeliveryDiagnosticsSnapshot{
		SpanSpooled: d.spanSpooled.Load(), SpanSpoolReplayed: d.spanSpoolReplayed.Load(), SpanSpoolPending: spoolPending,
		SpanSpoolDrops: d.spanSpoolDrops.Load(), SpanSpoolCorrupt: d.spanSpoolCorrupt.Load(),
		SpanQueueDrops: d.spanQueueDrops.Load(), SpanQueueByteDrops: d.spanQueueByteDrops.Load(), SpanExportFailures: d.spanExportFailures.Load(),
		MaskedSpanDrops: d.maskedSpanDrops.Load(), UploadAuthorityAvailable: d.uploadAuthorityAvailable.Load(),
		TypedMediaUploads: d.typedMediaUploads.Load(), TypedMediaUploadFailures: d.typedMediaUploadFailures.Load(),
		OTLPOverflowUploads: d.otlpOverflowUploads.Load(), OTLPOverflowFailures: d.otlpOverflowFailures.Load(),
		OTLPOverflowUnavailable: d.otlpOverflowUnavailable.Load(), LastUploadFailure: cloneUploadFailure(d.lastUploadFailure.Load()),
	}
}

func (d *deliveryDiagnostics) recordUploadFailure(err error) {
	if d == nil {
		return
	}
	diagnostic := &UploadFailureDiagnostic{Stage: "upload", ReasonCode: "unknown", Retryable: false}
	var failure *uploadFailure
	if errors.As(err, &failure) {
		diagnostic.Stage = failure.stage
		diagnostic.ReasonCode = failure.reasonCode
		diagnostic.Retryable = failure.retryable
	}
	d.lastUploadFailure.Store(diagnostic)
}

func cloneUploadFailure(value *UploadFailureDiagnostic) *UploadFailureDiagnostic {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

// deliveryQueue bounds ended-but-not-yet-exported spans by count and by an
// estimate of their retained attribute bytes. With the 10k attribute budget a
// long conversation can make each LLM span hundreds of KB, so the slot count
// alone does not bound memory when export stalls. Spans are dropped whole and
// counted; attributes are never truncated here.
type deliveryQueue struct {
	slots    chan struct{}
	diag     *deliveryDiagnostics
	maxBytes int64

	mu    sync.Mutex
	used  int64
	sizes map[spanKey][]int64
}

type spanKey struct {
	trace trace.TraceID
	span  trace.SpanID
}

func newDeliveryQueue(capacity int, diag *deliveryDiagnostics) *deliveryQueue {
	return newByteBoundedDeliveryQueue(capacity, defaultMaxQueueBytes, diag)
}

func newByteBoundedDeliveryQueue(capacity int, maxBytes int64, diag *deliveryDiagnostics) *deliveryQueue {
	return &deliveryQueue{
		slots: make(chan struct{}, capacity), diag: diag, maxBytes: maxBytes,
		sizes: make(map[spanKey][]int64),
	}
}

func keyOf(span sdktrace.ReadOnlySpan) spanKey {
	sc := span.SpanContext()
	return spanKey{trace: sc.TraceID(), span: sc.SpanID()}
}

// acquire admits span or counts it as dropped.
func (q *deliveryQueue) acquire(span sdktrace.ReadOnlySpan) bool {
	ok, byteLimited := q.tryAcquire(span)
	if !ok {
		q.diag.spanQueueDrops.Add(1)
		if byteLimited {
			q.diag.spanQueueByteDrops.Add(1)
		}
	}
	return ok
}

// tryAcquire admits span if the queue has a slot and byte budget, and reports
// whether a refusal was the byte budget. It does not count drops, so a caller
// that can spool the span instead is not charged for a loss.
func (q *deliveryQueue) tryAcquire(span sdktrace.ReadOnlySpan) (ok, byteLimited bool) {
	size := estimateSpanBytes(span)
	q.mu.Lock()
	// A single span larger than the whole budget is still admitted into an
	// empty queue so it cannot be starved forever.
	if q.maxBytes > 0 && q.used > 0 && q.used+size > q.maxBytes {
		q.mu.Unlock()
		return false, true
	}
	select {
	case q.slots <- struct{}{}:
	default:
		q.mu.Unlock()
		return false, false
	}
	q.used += size
	key := keyOf(span)
	q.sizes[key] = append(q.sizes[key], size)
	q.mu.Unlock()
	return true, false
}

func (q *deliveryQueue) release(spans []sdktrace.ReadOnlySpan) {
	q.mu.Lock()
	for _, span := range spans {
		if span == nil {
			continue
		}
		key := keyOf(span)
		if held := q.sizes[key]; len(held) > 0 {
			q.used -= held[0]
			if len(held) == 1 {
				delete(q.sizes, key)
			} else {
				q.sizes[key] = held[1:]
			}
		}
		select {
		case <-q.slots:
		default:
		}
	}
	if q.used < 0 {
		q.used = 0
	}
	q.mu.Unlock()
}

func (q *deliveryQueue) usedBytes() int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.used
}

// estimateSpanBytes is a cheap upper-ish estimate of what an ended span keeps
// alive: its name, attribute keys and values, and event/link attributes.
func estimateSpanBytes(span sdktrace.ReadOnlySpan) int64 {
	const overhead = 256
	total := int64(overhead + len(span.Name()))
	total += attributesBytes(span.Attributes())
	for _, event := range span.Events() {
		total += int64(64+len(event.Name)) + attributesBytes(event.Attributes)
	}
	for _, link := range span.Links() {
		total += 64 + attributesBytes(link.Attributes)
	}
	return total
}

func attributesBytes(kvs []attribute.KeyValue) int64 {
	var total int64
	for _, kv := range kvs {
		total += int64(32 + len(kv.Key))
		switch kv.Value.Type() {
		case attribute.STRING:
			total += int64(len(kv.Value.AsString()))
		case attribute.STRINGSLICE:
			for _, v := range kv.Value.AsStringSlice() {
				total += int64(16 + len(v))
			}
		case attribute.BOOLSLICE:
			total += int64(len(kv.Value.AsBoolSlice()))
		case attribute.INT64SLICE:
			total += int64(8 * len(kv.Value.AsInt64Slice()))
		case attribute.FLOAT64SLICE:
			total += int64(8 * len(kv.Value.AsFloat64Slice()))
		default:
			total += 8
		}
	}
	return total
}

// boundedSpanProcessor bounds ended-but-not-yet-exported spans before OTel's
// private queue can overflow. Slots cover all ended-but-not-yet-attempted
// spans, including the processor's in-progress batch.
//
// When the in-memory queue is full, spans go to the on-disk spool (if one is
// configured) and are replayed in order as the exporter frees space, so a
// stalled or slow exporter does not lose captured spans. Without a spool the
// old behavior applies: the span is dropped whole and counted.
type boundedSpanProcessor struct {
	next    sdktrace.SpanProcessor
	queue   *deliveryQueue
	media   *internalmedia.Store
	spool   *spanSpool
	stopped atomic.Bool

	startOnce sync.Once
	stopCh    chan struct{}
	doneCh    chan struct{}
	replayMu  sync.Mutex
	held      sdktrace.ReadOnlySpan
}

const spoolReplayInterval = 50 * time.Millisecond

func (p *boundedSpanProcessor) OnStart(ctx context.Context, span sdktrace.ReadWriteSpan) {
	if !p.stopped.Load() && p.media != nil && span != nil && span.SpanContext().IsSampled() {
		internalmedia.RegisterSpan(span.SpanContext(), p.media)
	}
	p.next.OnStart(ctx, span)
}

func (p *boundedSpanProcessor) OnEnd(span sdktrace.ReadOnlySpan) {
	if p.stopped.Load() || span == nil || span.SpanContext().TraceFlags()&trace.FlagsSampled == 0 {
		if span != nil {
			internalmedia.DiscardSpan(span.SpanContext())
		}
		return
	}
	if p.spool == nil {
		if p.queue.acquire(span) {
			p.next.OnEnd(span)
			return
		}
		internalmedia.DiscardSpan(span.SpanContext())
		return
	}
	p.startReplay()
	// Older spans are on disk: keep arrival order by queueing behind them.
	if p.spool.empty() {
		if ok, _ := p.queue.tryAcquire(span); ok {
			p.next.OnEnd(span)
			return
		}
	}
	if err := p.spool.write(span); err != nil {
		p.queue.diag.spanQueueDrops.Add(1)
		p.queue.diag.spanSpoolDrops.Add(1)
		internalmedia.DiscardSpan(span.SpanContext())
		return
	}
	p.queue.diag.spanSpooled.Add(1)
}

func (p *boundedSpanProcessor) startReplay() {
	p.startOnce.Do(func() {
		p.stopCh, p.doneCh = make(chan struct{}), make(chan struct{})
		go func() {
			defer close(p.doneCh)
			ticker := time.NewTicker(spoolReplayInterval)
			defer ticker.Stop()
			for {
				p.replay()
				select {
				case <-p.stopCh:
					return
				case <-ticker.C:
				}
			}
		}()
	})
}

// replay moves spooled spans into the memory queue while it has room. It
// reports whether it handed over at least one span.
func (p *boundedSpanProcessor) replay() bool {
	if p.spool == nil {
		return false
	}
	p.replayMu.Lock()
	defer p.replayMu.Unlock()
	progressed := false
	for {
		span := p.held
		p.held = nil
		if span == nil {
			var corrupt int64
			var ok bool
			span, corrupt, ok = p.spool.next()
			if corrupt > 0 {
				p.queue.diag.spanSpoolCorrupt.Add(uint64(corrupt))
			}
			if !ok {
				return progressed
			}
		}
		if ok, _ := p.queue.tryAcquire(span); !ok {
			p.held = span
			return progressed
		}
		p.next.OnEnd(span)
		p.queue.diag.spanSpoolReplayed.Add(1)
		progressed = true
	}
}

func (p *boundedSpanProcessor) spoolDrained() bool {
	p.replayMu.Lock()
	defer p.replayMu.Unlock()
	return p.held == nil && (p.spool == nil || p.spool.empty())
}

// drainSpool keeps replaying and flushing until the spool is empty or ctx ends.
func (p *boundedSpanProcessor) drainSpool(ctx context.Context) error {
	if p.spool == nil {
		return nil
	}
	for !p.spoolDrained() {
		if err := ctx.Err(); err != nil {
			return err
		}
		progressed := p.replay()
		if err := p.next.ForceFlush(ctx); err != nil {
			return err
		}
		if !progressed {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(spoolReplayInterval):
			}
		}
	}
	return nil
}

func (p *boundedSpanProcessor) ForceFlush(ctx context.Context) error {
	err := p.drainSpool(ctx)
	if flushErr := p.next.ForceFlush(ctx); err == nil {
		err = flushErr
	}
	return err
}

func (p *boundedSpanProcessor) Shutdown(ctx context.Context) error {
	p.stopped.Store(true)
	var drainErr error
	if p.spool != nil {
		p.startOnce.Do(func() {})
		if p.stopCh != nil {
			close(p.stopCh)
			<-p.doneCh
		}
		drainErr = p.drainSpool(ctx)
		p.replayMu.Lock()
		if p.held != nil {
			// Still undelivered at the deadline: put it back on disk.
			if err := p.spool.write(p.held); err != nil {
				p.queue.diag.spanSpoolDrops.Add(1)
			}
			p.held = nil
		}
		p.replayMu.Unlock()
	}
	err := p.next.Shutdown(ctx)
	if p.spool != nil {
		p.spool.close()
	}
	if err == nil {
		err = drainErr
	}
	return err
}

// GetDeliveryDiagnostics returns counters for the Client bound to ctx, or the
// process-wide Neatlogs pipeline when no Client is bound.
func GetDeliveryDiagnostics(ctx context.Context) DeliveryDiagnosticsSnapshot {
	if client, ok := ClientFromContext(ctx); ok {
		return client.DeliveryDiagnostics()
	}
	global.mu.Lock()
	runtime := global.runtime
	last := global.lastDelivery
	global.mu.Unlock()
	if runtime == nil {
		return last
	}
	return runtime.delivery.snapshot()
}
