package neatlogs

import (
	"context"

	"go.opentelemetry.io/otel/attribute"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	attrs "github.com/neatlogs/neatlogs-go/internal/attributes"
)

// identityProcessor stamps session + end-user identity onto ROOT spans at start
// time, reading it from the span's start context (where neatlogs.Identify put
// it). As a SpanProcessor it sees every span created on the private Neatlogs
// provider, including spans created by frameworks that accept an injected
// tracer/provider.
//
// Identity is root-only; child spans are skipped (the backend rolls the root's
// value up to the trace and its session).
type identityProcessor struct{}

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
		s.SetAttributes(
			attribute.String(attrs.SessionName, sessionName),
			attribute.String(internalContextSessionIDKey, sessionID),
			attribute.String(internalContextSessionNameKey, sessionName),
		)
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

func (p *identityProcessor) OnEnd(sdktrace.ReadOnlySpan)      {}
func (p *identityProcessor) Shutdown(context.Context) error   { return nil }
func (p *identityProcessor) ForceFlush(context.Context) error { return nil }

// completionMarkerName is the internal span the backend uses to finalize a
// trace. The Python and TypeScript SDKs emit the same marker; without it the
// backend receives spans but never surfaces the completed trace.
const completionMarkerName = "neatlogs.trace.complete"
