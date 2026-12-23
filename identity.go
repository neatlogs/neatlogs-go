package neatlogs

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Request-scoped session & end-user identity.
//
// Session and end-user identity are PER-REQUEST, not process-global, so they are
// never set on Init. Bind them on the context with Identify, then pass that
// context into Trace and/or your wrapped calls — the trace root (including the
// auto-root opened by WrapGenAI / WrapModel) reads identity from the context:
//
//	ctx = neatlogs.Identify(ctx, neatlogs.IdentifyOptions{
//	    SessionID: "chat_123", SessionName: "Billing help", EndUserID: "user_456",
//	    EndUserMetadata: map[string]any{"plan": "pro"},
//	})
//	ctx, span, end := neatlogs.Trace(ctx, "chat_turn") // reads identity from ctx
//	gc.GenerateContent(ctx, ...)                        // wrapper auto-root too
//
// This is the Go equivalent of Python's `with neatlogs.identify(...)` and
// TypeScript's `neatlogs.identify({...}, fn)`. It is backed by context.Context,
// so it propagates through the call tree (and across goroutines that carry the
// context), exactly like OpenTelemetry's own context.
//
// Identity is stamped on the ROOT span only; the backend rolls it up to the
// trace and its session. To change identity for a later turn, call Identify
// again with new values — it returns a fresh derived context.

type contextKey int

const (
	sessionIDKey contextKey = iota
	sessionNameKey
	parentSessionIDKey
	sessionFeatureNameKey
	sessionEntryPointKey
	endUserIDKey
	endUserMetadataKey
)

const (
	maxSessionNameRawBytes      = 65536
	maxSessionNameCleanedRunes  = 1024
	maxSessionNameTokenExtRunes = 512
	maxSessionNameTokenExtBytes = 4096
	maxSessionNameRunes         = 255
	redactedSessionToken        = "[REDACTED]"
)

// sessionNameSecretPatterns scrubs high-confidence secret/credential tokens
// using Go's stdlib RE2 engine (linear-time guaranteed). Bearer runs before
// JWT and API key patterns so "Bearer <token>" becomes a single "[REDACTED]".
var sessionNameSecretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]{16,}`),
	regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*(?:PRIVATE(?: KEY(?: BLOCK)?)?-{0,5}|[A-Z0-9]+-----)[\s\S]*?(?:-----END [A-Z0-9 ]+-----|$)`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}(?:\.[A-Za-z0-9_-]*)?`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`),
	regexp.MustCompile(`\b(?:nli|nlsa|nloa|nlor|nldc|nlpk|nlac|nlw)_[A-Za-z0-9_-]{12,}`),
	regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}`),
	regexp.MustCompile(`\b(?:gh[pousr]|github_pat)_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}`),
}

// IdentifyOptions carries the request-scoped identity for Identify. All fields
// are optional; only set ones are bound onto the context.
type IdentifyOptions struct {
	SessionID          string
	SessionName        string
	ParentSessionID    string
	SessionFeatureName string
	SessionEntryPoint  string
	EndUserID          string
	EndUserMetadata    map[string]any
}

// Identify returns a copy of ctx carrying the given session + end-user identity.
// It is the single entry point for session/end-user on the Go SDK. Pass the
// returned context into Trace and/or your wrapped LLM calls; the (auto-)root
// span picks the identity up. Only set fields are bound, so calling Identify
// again overrides individual fields without clearing the others — except that
// switching to a new SessionID without a non-empty sanitized SessionName clears
// any inherited SessionName so a child session never silently inherits its
// parent's title. When SessionID is empty or unchanged, a blank or
// whitespace-only SessionName is ignored (matching SessionFeatureName and
// SessionEntryPoint), preserving any previously bound SessionName.
func Identify(ctx context.Context, opts IdentifyOptions) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	prevSessionID, _ := ctx.Value(sessionIDKey).(string)
	if opts.SessionID != "" {
		ctx = context.WithValue(ctx, sessionIDKey, opts.SessionID)
	}
	if sanitizedName := sanitizeSessionName(opts.SessionName); sanitizedName != "" {
		ctx = context.WithValue(ctx, sessionNameKey, sanitizedName)
	} else if opts.SessionID != "" && opts.SessionID != prevSessionID {
		ctx = context.WithValue(ctx, sessionNameKey, "")
	}
	if parentID := strings.TrimSpace(opts.ParentSessionID); parentID != "" {
		sessionID, _ := ctx.Value(sessionIDKey).(string)
		if parentID != strings.TrimSpace(sessionID) {
			ctx = context.WithValue(ctx, parentSessionIDKey, parentID)
		}
	}
	if featureName := strings.TrimSpace(opts.SessionFeatureName); featureName != "" {
		ctx = context.WithValue(ctx, sessionFeatureNameKey, featureName)
	}
	if entryPoint := strings.TrimSpace(opts.SessionEntryPoint); entryPoint != "" {
		ctx = context.WithValue(ctx, sessionEntryPointKey, entryPoint)
	}
	if opts.EndUserID != "" {
		ctx = context.WithValue(ctx, endUserIDKey, opts.EndUserID)
	}
	if opts.EndUserMetadata != nil {
		ctx = context.WithValue(ctx, endUserMetadataKey, opts.EndUserMetadata)
	}
	return ctx
}

// sanitizeSessionName cleans a session title fail-open in a single linear pass:
// streams UTF-8 runes up to a bounded raw DoS ceiling, strips invalid UTF-8 and
// ASCII/C1/Bidi/zero-width control runes, collapses whitespace runs on the fly
// into a bounded pre-scrubbing rune buffer (extending through boundary-straddling
// tokens so secrets are never truncated below their match patterns), scrubs
// high-confidence secret tokens with linear-time RE2 regexes before applying
// the final 255-rune cap and trimming. Returns "" when empty so callers omit
// the attribute.
func sanitizeSessionName(raw string) string {
	if raw == "" {
		return ""
	}

	runes := make([]rune, 0, min(len(raw), maxSessionNameRunes))
	pos := 0
	pendingSpace := false
	inToken := false
	tokenStart := 0

	for pos < len(raw) && pos < maxSessionNameRawBytes && len(runes) < maxSessionNameCleanedRunes {
		r, size := utf8.DecodeRuneInString(raw[pos:])
		if r == utf8.RuneError && size == 1 {
			pos += size
			continue
		}
		if isASCIIWhitespace(r) {
			pos += size
			if len(runes) > 0 {
				pendingSpace = true
			}
			inToken = false
			continue
		}
		if isStrippedSessionNameControl(r) {
			pos += size
			continue
		}
		if unicode.IsSpace(r) {
			pos += size
			if len(runes) > 0 {
				pendingSpace = true
			}
			inToken = false
			continue
		}
		if pendingSpace {
			if len(runes)+1 >= maxSessionNameCleanedRunes {
				break
			}
			runes = append(runes, ' ')
			pendingSpace = false
		}
		if !inToken {
			inToken = true
			tokenStart = len(runes)
		}
		runes = append(runes, r)
		pos += size
	}

	if inToken && pos < len(raw) {
		extByteLimit := pos + maxSessionNameTokenExtBytes
		extRuneLimit := len(runes) + maxSessionNameTokenExtRunes
		byteTruncated := false
		runeTruncated := false

		for pos < len(raw) {
			if pos >= extByteLimit {
				byteTruncated = true
				break
			}
			r, size := utf8.DecodeRuneInString(raw[pos:])
			pos += size
			if r == utf8.RuneError && size == 1 {
				continue
			}
			if isASCIIWhitespace(r) {
				break
			}
			if isStrippedSessionNameControl(r) {
				continue
			}
			if unicode.IsSpace(r) {
				break
			}
			if len(runes) >= extRuneLimit {
				runeTruncated = true
				break
			}
			runes = append(runes, r)
		}

		if byteTruncated || (runeTruncated && tokenStart > 0) {
			runes = runes[:tokenStart]
			for len(runes) > 0 && runes[len(runes)-1] == ' ' {
				runes = runes[:len(runes)-1]
			}
		}
	}

	if len(runes) == 0 {
		return ""
	}

	cleaned := string(runes)
	for _, pattern := range sessionNameSecretPatterns {
		cleaned = pattern.ReplaceAllString(cleaned, redactedSessionToken)
	}
	return collapseAndCapRunes(cleaned, maxSessionNameRunes)
}

func collapseAndCapRunes(s string, maxRunes int) string {
	runes := make([]rune, 0, min(len(s), maxRunes))
	pendingSpace := false
	for _, r := range s {
		if isASCIIWhitespace(r) || unicode.IsSpace(r) {
			if len(runes) > 0 {
				pendingSpace = true
			}
			continue
		}
		if pendingSpace {
			if len(runes)+1 >= maxRunes {
				break
			}
			runes = append(runes, ' ')
			pendingSpace = false
		}
		if len(runes) >= maxRunes {
			break
		}
		runes = append(runes, r)
	}
	return strings.TrimSpace(string(runes))
}

func isASCIIWhitespace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	default:
		return false
	}
}

func isStrippedSessionNameControl(r rune) bool {
	switch {
	case r >= 0x00 && r <= 0x1F:
		return true
	case r == 0x7F:
		return true
	case r >= 0x80 && r <= 0x9F:
		return true
	case r == 0x00AD:
		return true
	case r == 0x061C:
		return true
	case r >= 0x200B && r <= 0x200F:
		return true
	case r >= 0x202A && r <= 0x202E:
		return true
	case r == 0x2060:
		return true
	case r >= 0x2066 && r <= 0x2069:
		return true
	case r == 0xFEFF:
		return true
	default:
		return false
	}
}

// sessionIdentityFromContext returns the session identity and optional
// hierarchy/discovery metadata bound to ctx. Invalid optional metadata is
// ignored so identity enrichment can never prevent a span from starting.
func sessionIdentityFromContext(ctx context.Context) (
	sessionID string,
	sessionName string,
	parentSessionID string,
	featureName string,
	entryPoint string,
) {
	if ctx == nil {
		return "", "", "", "", ""
	}
	sessionID, _ = ctx.Value(sessionIDKey).(string)
	sessionName, _ = ctx.Value(sessionNameKey).(string)
	parentSessionID, _ = ctx.Value(parentSessionIDKey).(string)
	featureName, _ = ctx.Value(sessionFeatureNameKey).(string)
	entryPoint, _ = ctx.Value(sessionEntryPointKey).(string)

	parentSessionID = strings.TrimSpace(parentSessionID)
	if parentSessionID == strings.TrimSpace(sessionID) {
		parentSessionID = ""
	}
	return sessionID, sanitizeSessionName(sessionName), parentSessionID, strings.TrimSpace(featureName), strings.TrimSpace(entryPoint)
}

// endUserFromContext returns the end-user id and metadata bound to ctx. Either
// may be zero-valued when unset.
func endUserFromContext(ctx context.Context) (string, map[string]any) {
	if ctx == nil {
		return "", nil
	}
	id, _ := ctx.Value(endUserIDKey).(string)
	meta, _ := ctx.Value(endUserMetadataKey).(map[string]any)
	return id, meta
}

// encodeEndUserMetadata JSON-encodes end-user metadata to a string for the span
// attribute. Returns "" for nil/empty maps or on marshal failure.
func encodeEndUserMetadata(meta map[string]any) string {
	if len(meta) == 0 {
		return ""
	}
	b, err := json.Marshal(meta)
	if err != nil {
		return ""
	}
	return string(b)
}
