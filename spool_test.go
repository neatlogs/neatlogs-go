package neatlogs

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// gatedExporter records every exported span and blocks until opened, which
// models a stalled exporter that later recovers.
type gatedExporter struct {
	mu     sync.Mutex
	open   chan struct{}
	opened bool
	got    map[string]int
}

func newGatedExporter() *gatedExporter {
	return &gatedExporter{open: make(chan struct{}), got: map[string]int{}}
}

func (e *gatedExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	select {
	case <-e.open:
	case <-ctx.Done():
		return ctx.Err()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, s := range spans {
		e.got[s.SpanContext().SpanID().String()]++
	}
	return nil
}
func (e *gatedExporter) Shutdown(context.Context) error { return nil }
func (e *gatedExporter) release() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.opened {
		e.opened = true
		close(e.open)
	}
}
func (e *gatedExporter) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.got)
}
func (e *gatedExporter) maxDeliveries() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	most := 0
	for _, n := range e.got {
		if n > most {
			most = n
		}
	}
	return most
}

func spanN(n int, payload int) sdktrace.ReadOnlySpan {
	var id trace.SpanID
	id[0], id[1], id[2] = byte(n>>16), byte(n>>8), byte(n)
	id[7] = 1
	return tracetest.SpanStub{
		Name: "llm",
		SpanContext: trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: trace.TraceID{9}, SpanID: id, TraceFlags: trace.FlagsSampled,
		}),
		Attributes: []attribute.KeyValue{attribute.String("neatlogs.llm.input_messages.0.content", strings.Repeat("x", payload))},
	}.Snapshot()
}

type spoolPipeline struct {
	exp   *gatedExporter
	queue *deliveryQueue
	diag  *deliveryDiagnostics
	proc  *boundedSpanProcessor
	spool *spanSpool
}

func newSpoolPipeline(t *testing.T, dir string, queueBytes int64, spoolBytes int64) *spoolPipeline {
	t.Helper()
	diag := &deliveryDiagnostics{}
	queue := newByteBoundedDeliveryQueue(defaultMaxQueueSize, queueBytes, diag)
	exp := newGatedExporter()
	bsp := sdktrace.NewBatchSpanProcessor(&releasingExporter{next: exp, release: queue.release},
		sdktrace.WithMaxQueueSize(defaultMaxQueueSize), sdktrace.WithMaxExportBatchSize(20),
		sdktrace.WithBatchTimeout(20*time.Millisecond))
	spool, err := newSpanSpool(dir, false, spoolBytes)
	if err != nil {
		t.Fatal(err)
	}
	diag.spoolPending = spool.pendingCount
	return &spoolPipeline{exp: exp, queue: queue, diag: diag, spool: spool,
		proc: &boundedSpanProcessor{next: bsp, queue: queue, spool: spool}}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// The regression the review asked for: exceed the queue byte limit while the
// exporter is stalled, restore the exporter, and every span is delivered.
func TestSpoolPreservesEverySpanWhenExporterStallsPastByteLimit(t *testing.T) {
	p := newSpoolPipeline(t, t.TempDir(), 20_000, 0)
	const total = 300
	for n := 0; n < total; n++ {
		p.proc.OnEnd(spanN(n, 2000))
	}
	if got := p.diag.snapshot(); got.SpanSpooled == 0 {
		t.Fatalf("expected spans to spool past the byte budget, got %+v", got)
	}
	if used := p.queue.usedBytes(); used > 20_000+3000 {
		t.Fatalf("queue holds %d bytes, over its budget", used)
	}
	p.exp.release()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := p.proc.ForceFlush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
	waitFor(t, "all spans delivered", func() bool { return p.exp.count() == total })
	got := p.diag.snapshot()
	if got.SpanQueueDrops != 0 || got.SpanSpoolDrops != 0 || got.SpanSpoolCorrupt != 0 || got.SpanSpoolPending != 0 {
		t.Fatalf("lost or stuck spans: %+v", got)
	}
	if got.SpanSpoolReplayed != got.SpanSpooled {
		t.Fatalf("spooled %d, replayed %d", got.SpanSpooled, got.SpanSpoolReplayed)
	}
	if p.exp.maxDeliveries() != 1 {
		t.Fatal("a span was delivered more than once")
	}
	if err := p.proc.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

// Sustained pressure: producers keep writing while the exporter is slow, then
// recovers part way through.
func TestSpoolSustainedPressureThenRecovery(t *testing.T) {
	p := newSpoolPipeline(t, t.TempDir(), 10_000, 0)
	const producers, each = 4, 100
	var wg sync.WaitGroup
	for g := 0; g < producers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for n := 0; n < each; n++ {
				p.proc.OnEnd(spanN(g*1000+n, 1500))
				if g == 0 && n == each/2 {
					p.exp.release()
				}
			}
		}(g)
	}
	wg.Wait()
	p.exp.release()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := p.proc.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if got := p.exp.count(); got != producers*each {
		t.Fatalf("delivered %d of %d, diag %+v", got, producers*each, p.diag.snapshot())
	}
}

// Shutdown with a recovered exporter drains the spool before returning.
func TestSpoolShutdownDrainsPendingSpans(t *testing.T) {
	p := newSpoolPipeline(t, t.TempDir(), 5_000, 0)
	for n := 0; n < 50; n++ {
		p.proc.OnEnd(spanN(n, 2000))
	}
	p.exp.release()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := p.proc.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if p.exp.count() != 50 {
		t.Fatalf("delivered %d of 50", p.exp.count())
	}
}

// Restart recovery: spans left on disk by one process are replayed by the next
// process opened on the same directory.
func TestSpoolRecoversSpansAfterRestart(t *testing.T) {
	dir := t.TempDir()
	first := newSpoolPipeline(t, dir, 3_000, 0)
	for n := 0; n < 40; n++ {
		first.proc.OnEnd(spanN(n, 2000))
	}
	spooled := first.diag.snapshot().SpanSpooled
	if spooled == 0 {
		t.Fatal("nothing spooled")
	}
	// Simulate a crash: no drain, just drop the file handles.
	first.spool.close()

	second := newSpoolPipeline(t, dir, 1_000_000, 0)
	second.exp.release()
	if got := second.diag.snapshot().SpanSpoolPending; got != spooled {
		t.Fatalf("recovered %d pending, want %d", got, spooled)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	second.proc.startReplay()
	waitFor(t, "recovered spans delivered", func() bool { return uint64(second.exp.count()) >= spooled })
	if err := second.proc.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("spool files left after recovery: %d", len(entries))
	}
}

func TestSpoolDropsAndCountsAtDiskBudget(t *testing.T) {
	p := newSpoolPipeline(t, t.TempDir(), 1_000, 6_000)
	for n := 0; n < 20; n++ {
		p.proc.OnEnd(spanN(n, 1500))
	}
	got := p.diag.snapshot()
	if got.SpanSpoolDrops == 0 || got.SpanSpooled == 0 {
		t.Fatalf("expected both spooled and disk-budget drops, got %+v", got)
	}
	p.exp.release()
}

func TestSpoolUnwritableDirCountsDrops(t *testing.T) {
	dir := t.TempDir()
	p := newSpoolPipeline(t, dir, 1_000, 0)
	p.spool.mu.Lock()
	p.spool.dir = filepath.Join(dir, "missing", "gone")
	p.spool.mu.Unlock()
	for n := 0; n < 5; n++ {
		p.proc.OnEnd(spanN(n, 1500))
	}
	if got := p.diag.snapshot(); got.SpanSpoolDrops == 0 {
		t.Fatalf("expected spool drops when the disk is unwritable, got %+v", got)
	}
	p.exp.release()
}

func TestSpoolSkipsCorruptSegmentAndKeepsLaterSpans(t *testing.T) {
	dir := t.TempDir()
	spool, err := newSpanSpool(dir, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := spool.write(spanN(1, 10)); err != nil {
		t.Fatal(err)
	}
	spool.mu.Lock()
	spool.sealWriterLocked()
	spool.mu.Unlock()
	if err := spool.write(spanN(2, 10)); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	first := filepath.Join(dir, entries[0].Name())
	data, _ := os.ReadFile(first)
	data[len(data)-1] ^= 0xff
	if err := os.WriteFile(first, data, 0o600); err != nil {
		t.Fatal(err)
	}
	var corrupt int64
	var seen []string
	for {
		span, c, ok := spool.next()
		corrupt += c
		if !ok {
			break
		}
		seen = append(seen, span.SpanContext().SpanID().String())
	}
	if corrupt != 1 || len(seen) != 1 || seen[0] != spanN(2, 10).SpanContext().SpanID().String() {
		t.Fatalf("corrupt=%d seen=%v", corrupt, seen)
	}
	if !spool.empty() {
		t.Fatal("spool should be empty")
	}
}

func TestSpoolFilePermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "spool")
	spool, err := newSpanSpool(dir, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := spool.write(spanN(1, 10)); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(dir)
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", info.Mode().Perm())
	}
	entries, _ := os.ReadDir(dir)
	finfo, _ := entries[0].Info()
	if finfo.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %v", finfo.Mode().Perm())
	}
}

// The spooled form must export the same bytes as the original span.
func TestSpanEnvelopeRoundTripIsLossless(t *testing.T) {
	parent := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{7}, SpanID: trace.SpanID{3}, TraceFlags: trace.FlagsSampled})
	state, _ := trace.ParseTraceState("vendor=abc")
	stub := tracetest.SpanStub{
		Name: "round trip",
		SpanContext: trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: trace.TraceID{7}, SpanID: trace.SpanID{4}, TraceFlags: trace.FlagsSampled, TraceState: state,
		}),
		Parent:    parent,
		SpanKind:  trace.SpanKindClient,
		StartTime: time.Unix(1700000000, 123),
		EndTime:   time.Unix(1700000005, 456),
		Attributes: []attribute.KeyValue{
			attribute.String("s", "v"), attribute.Int64("i", -5), attribute.Float64("f", 1.5), attribute.Bool("b", true),
			attribute.StringSlice("ss", []string{"a", "b"}), attribute.Int64Slice("is", []int64{1, 2}),
			attribute.Float64Slice("fs", []float64{1.5}), attribute.BoolSlice("bs", []bool{true, false}),
			attribute.ByteSlice("by", []byte{1, 2, 3}),
		},
		Events: []sdktrace.Event{{Name: "e", Time: time.Unix(1700000001, 0), Attributes: []attribute.KeyValue{attribute.String("k", "v")}}},
		Links: []sdktrace.Link{{SpanContext: trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: trace.TraceID{8}, SpanID: trace.SpanID{9}, TraceFlags: trace.FlagsSampled}),
			Attributes: []attribute.KeyValue{attribute.Int("n", 1)}}},
		Status:               sdktrace.Status{Code: codes.Error, Description: "boom"},
		DroppedAttributes:    2,
		Resource:             resource.NewWithAttributes("https://schema", attribute.String("service.name", "svc")),
		InstrumentationScope: instrumentation.Scope{Name: "scope", Version: "1.2", SchemaURL: "https://scope"},
	}
	original := stub.Snapshot()
	encoded, err := encodeSpanEnvelope(original)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeSpanEnvelope(encoded)
	if err != nil {
		t.Fatal(err)
	}
	again, err := encodeSpanEnvelope(decoded)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != string(again) {
		t.Fatal("re-encoded span differs from the original encoding")
	}
	if decoded.Name() != "round trip" || decoded.Status().Code != codes.Error || len(decoded.Attributes()) != len(original.Attributes()) {
		t.Fatalf("decoded span lost fields: %+v", decoded)
	}
}

func TestDeliveryQueueWithoutSpoolStillDropsWhole(t *testing.T) {
	diag := &deliveryDiagnostics{}
	queue := newByteBoundedDeliveryQueue(10, 3000, diag)
	next := &retainingSpanProcessor{}
	proc := &boundedSpanProcessor{next: next, queue: queue}
	proc.OnEnd(stubSpan(1, 1000))
	proc.OnEnd(stubSpan(2, 1000))
	proc.OnEnd(stubSpan(3, 1000))
	if next.ended != 2 || diag.snapshot().SpanQueueByteDrops != 1 {
		t.Fatalf("forwarded=%d diag=%+v", next.ended, diag.snapshot())
	}
}

// TestSpoolStalledExporterBench repeats the 200-turn stalled-exporter workload
// with the spool on: heap stays near the byte budget and no span is lost.
// Opt-in: NEATLOGS_MEMBENCH=1 go test -run SpoolStalledExporterBench -v
func TestSpoolStalledExporterBench(t *testing.T) {
	if os.Getenv("NEATLOGS_MEMBENCH") == "" {
		t.Skip("set NEATLOGS_MEMBENCH=1")
	}
	p := newSpoolPipeline(t, t.TempDir(), defaultMaxQueueBytes, 0)
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanLimits(func() sdktrace.SpanLimits {
		l := sdktrace.NewSpanLimits()
		l.AttributeCountLimit = 10000
		return l
	}()), sdktrace.WithSpanProcessor(p.proc))
	tr := tp.Tracer("membench")
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	content := strings.Repeat("x", 992)
	const total = defaultMaxQueueSize + defaultMaxExportBatchSize
	for n := 0; n < total; n++ {
		_, sp := tr.Start(context.Background(), "llm")
		attrs := make([]attribute.KeyValue, 0, 200)
		for i := 0; i < 200; i++ {
			attrs = append(attrs, attribute.String("neatlogs.llm.input_messages."+itoa(i)+".content", content+itoa8(n)))
		}
		sp.SetAttributes(attrs...)
		sp.End()
	}
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	snap := p.diag.snapshot()
	t.Logf("spans=%d retained_heap=%.0f MB queue=%.0f MB spooled=%d pending=%d drops=%d",
		total, float64(after.HeapInuse-before.HeapInuse)/1e6, float64(p.queue.usedBytes())/1e6,
		snap.SpanSpooled, snap.SpanSpoolPending, snap.SpanQueueDrops)
	p.exp.release()
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	if err := tp.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if p.exp.count() != total {
		t.Fatalf("delivered %d of %d", p.exp.count(), total)
	}
	t.Logf("delivered %d of %d after recovery", p.exp.count(), total)
}
