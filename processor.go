package neatlogs

import (
	"context"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	oteltrace "go.opentelemetry.io/otel/trace"

	attrs "github.com/neatlogs/neatlogs-go/internal/attributes"
)

type contextSessionSpanKey struct {
	traceID oteltrace.TraceID
	spanID  oteltrace.SpanID
}

type contextSessionSnapshot struct {
	sessionID   string
	sessionName string
}

// contextSessionStore keeps context-derived session snapshots out of band per
// pipeline so post-start session.id overrides can drop stale context-inherited
// session names without consuming OTel span attribute slots.
type contextSessionStore struct {
	mu      sync.Mutex
	closed  bool
	entries map[contextSessionSpanKey]contextSessionSnapshot
}

func newContextSessionStore() *contextSessionStore {
	return &contextSessionStore{
		entries: make(map[contextSessionSpanKey]contextSessionSnapshot),
	}
}

func contextSessionKey(sc oteltrace.SpanContext) (contextSessionSpanKey, bool) {
	if !sc.SpanID().IsValid() {
		return contextSessionSpanKey{}, false
	}
	return contextSessionSpanKey{traceID: sc.TraceID(), spanID: sc.SpanID()}, true
}

func (s *contextSessionStore) set(sc oteltrace.SpanContext, snap contextSessionSnapshot) {
	if s == nil {
		return
	}
	key, ok := contextSessionKey(sc)
	if !ok {
		return
	}
	s.mu.Lock()
	if !s.closed {
		if s.entries == nil {
			s.entries = make(map[contextSessionSpanKey]contextSessionSnapshot)
		}
		s.entries[key] = snap
	}
	s.mu.Unlock()
}

func (s *contextSessionStore) take(sc oteltrace.SpanContext) (contextSessionSnapshot, bool) {
	if s == nil {
		return contextSessionSnapshot{}, false
	}
	key, ok := contextSessionKey(sc)
	if !ok {
		return contextSessionSnapshot{}, false
	}
	s.mu.Lock()
	snap, found := s.entries[key]
	if found {
		delete(s.entries, key)
	}
	s.mu.Unlock()
	return snap, found
}

func (s *contextSessionStore) delete(sc oteltrace.SpanContext) {
	if s == nil {
		return
	}
	key, ok := contextSessionKey(sc)
	if !ok {
		return
	}
	s.mu.Lock()
	delete(s.entries, key)
	s.mu.Unlock()
}

func (s *contextSessionStore) clear() {
	if s == nil {
		return
	}
	s.mu.Lock()
	clear(s.entries)
	s.mu.Unlock()
}

func (s *contextSessionStore) close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	s.entries = nil
	s.mu.Unlock()
}

func (s *contextSessionStore) len() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	n := len(s.entries)
	s.mu.Unlock()
	return n
}

// identityProcessor stamps session + end-user identity onto ROOT spans at start
// time, reading it from the span's start context (where neatlogs.Identify put
// it). As a SpanProcessor it sees every span created on the private Neatlogs
// provider, including spans created by frameworks that accept an injected
// tracer/provider.
//
// Identity is root-only; child spans are skipped (the backend rolls the root's
// value up to the trace and its session).
type identityProcessor struct {
	contextSessions *contextSessionStore
}

var _ sdktrace.SpanProcessor = (*identityProcessor)(nil)

const (
	vendorSessionIDKey            = "session.id"
	internalContextSessionIDKey   = "neatlogs._internal.ctx_session_id"
	internalContextSessionNameKey = "neatlogs._internal.ctx_session_name"
)

func (p *identityProcessor) OnStart(parent context.Context, s sdktrace.ReadWriteSpan) {
	if s == nil || s.Parent().IsValid() {
		return // not a root span
	}
	sessionID, sessionName, parentSessionID, featureName, entryPoint := sessionIdentityFromContext(parent)
	explicitSessionID, hasExplicitSessionID := explicitSpanSessionID(s)
	if !hasExplicitSessionID && sessionID != "" {
		s.SetAttributes(attribute.String(attrs.SessionID, sessionID))
	}
	effectiveStartSessionID := sessionID
	if hasExplicitSessionID {
		effectiveStartSessionID = explicitSessionID
	}
	if existing, hasExplicit := spanAttribute(s, attrs.SessionName); hasExplicit {
		if existing.Type() == attribute.STRING {
			s.SetAttributes(attribute.String(attrs.SessionName, sanitizeSessionName(existing.AsString())))
		} else {
			s.SetAttributes(attribute.String(attrs.SessionName, ""))
		}
	} else if sessionName != "" && effectiveStartSessionID == sessionID {
		s.SetAttributes(attribute.String(attrs.SessionName, sessionName))
		if p.contextSessions != nil && s.IsRecording() && s.SpanContext().IsSampled() {
			if stampedName, ok := spanAttribute(s, attrs.SessionName); ok &&
				stampedName.Type() == attribute.STRING &&
				stampedName.AsString() != "" {
				recordedSessionID := sessionID
				if stampedID, hasID := explicitSpanSessionID(s); hasID {
					recordedSessionID = stampedID
				}
				p.contextSessions.set(s.SpanContext(), contextSessionSnapshot{
					sessionID:   recordedSessionID,
					sessionName: stampedName.AsString(),
				})
			}
		}
	}
	if parentSessionID != "" {
		s.SetAttributes(attribute.String(attrs.SessionParentID, parentSessionID))
	}
	if featureName != "" {
		s.SetAttributes(attribute.String(attrs.SessionFeatureName, featureName))
	}
	if entryPoint != "" {
		s.SetAttributes(attribute.String(attrs.SessionEntryPoint, entryPoint))
	}
	if id, meta := endUserFromContext(parent); id != "" || meta != nil {
		if id != "" {
			s.SetAttributes(attribute.String(attrs.EndUserID, id))
		}
		if encoded := encodeEndUserMetadata(meta); encoded != "" {
			s.SetAttributes(attribute.String(attrs.EndUserMetadata, encoded))
		}
	}
}

func explicitSpanSessionID(s sdktrace.ReadOnlySpan) (string, bool) {
	if v, ok := spanAttribute(s, vendorSessionIDKey); ok && v.Type() == attribute.STRING && v.AsString() != "" {
		return v.AsString(), true
	}
	if v, ok := spanAttribute(s, attrs.SessionID); ok && v.Type() == attribute.STRING && v.AsString() != "" {
		return v.AsString(), true
	}
	return "", false
}

func spanAttribute(s sdktrace.ReadOnlySpan, key string) (attribute.Value, bool) {
	var (
		val   attribute.Value
		found bool
	)
	for _, kv := range s.Attributes() {
		if string(kv.Key) == key {
			val = kv.Value
			found = true
		}
	}
	return val, found
}

func (p *identityProcessor) OnEnd(s sdktrace.ReadOnlySpan) {
	if s != nil && !s.SpanContext().IsSampled() {
		p.contextSessions.delete(s.SpanContext())
	}
}

func (p *identityProcessor) Shutdown(context.Context) error {
	p.contextSessions.close()
	return nil
}

func (p *identityProcessor) ForceFlush(context.Context) error { return nil }

// completionMarkerName is the internal span the backend uses to finalize a
// trace. The Python and TypeScript SDKs emit the same marker; without it the
// backend receives spans but never surfaces the completed trace.
const completionMarkerName = "neatlogs.trace.complete"
