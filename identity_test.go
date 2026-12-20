package neatlogs

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	attrs "github.com/neatlogs/neatlogs-go/internal/attributes"
)

func TestSanitizeSessionName_ControlsAndWhitespace(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "empty",
			in:   "",
			want: "",
		},
		{
			name: "ascii whitespace only",
			in:   "  \t\r\n\v\f  ",
			want: "",
		},
		{
			name: "unicode whitespace only",
			in:   "\u00a0\u2000\u3000",
			want: "",
		},
		{
			name: "controls and bidi only",
			in:   "\x00\x01\x1f\x7f\u0080\u0085\u009f\u061c\u200e\u200f\u202a\u202e\u2066\u2069",
			want: "",
		},
		{
			name: "collapse mixed whitespace runs and trim",
			in:   "  Billing\t\tIssue\r\n  Q4\u00a0\u3000Review  ",
			want: "Billing Issue Q4 Review",
		},
		{
			name: "strip ascii c1 and bidi controls without merging space-separated words",
			in:   " \x00Hello \u202e \x07World\x7f\u0080\u0085\u009f\u061c\u200e\u200f\u202a\u202b\u202c\u202d\u2066\u2067\u2068\u2069! ",
			want: "Hello World!",
		},
		{
			name: "strip inline control characters",
			in:   "Fix\x00Bug\x1b[31mNow\x7f",
			want: "FixBug[31mNow",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeSessionName(tc.in)
			if got != tc.want {
				t.Errorf("sanitizeSessionName(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Errorf("sanitizeSessionName(%q) produced invalid UTF-8: %x", tc.in, []byte(got))
			}
		})
	}
}

func TestSanitizeSessionName_RuneSafeTruncation(t *testing.T) {
	t.Run("260 4-byte emoji truncated to exact 255 runes", func(t *testing.T) {
		in := strings.Repeat("🚀", 260)
		got := sanitizeSessionName(in)
		if !utf8.ValidString(got) {
			t.Fatalf("result is not valid UTF-8")
		}
		if count := utf8.RuneCountInString(got); count != maxSessionNameRunes {
			t.Fatalf("rune count = %d, want %d", count, maxSessionNameRunes)
		}
		if len(got) != maxSessionNameRunes*4 {
			t.Fatalf("byte len = %d, want %d", len(got), maxSessionNameRunes*4)
		}
		if got != strings.Repeat("🚀", maxSessionNameRunes) {
			t.Fatalf("unexpected truncated emoji content")
		}
	})

	t.Run("600 4-byte emoji exceeding 2048 scan byte cap", func(t *testing.T) {
		in := strings.Repeat("🚀", 600) // 2400 bytes > 2048
		got := sanitizeSessionName(in)
		if !utf8.ValidString(got) {
			t.Fatalf("result is not valid UTF-8")
		}
		if count := utf8.RuneCountInString(got); count != maxSessionNameRunes {
			t.Fatalf("rune count = %d, want %d", count, maxSessionNameRunes)
		}
	})

	t.Run("4-byte emoji straddling 2048 byte scan boundary never splits UTF-8", func(t *testing.T) {
		for _, prefixLen := range []int{2045, 2046, 2047, 2048} {
			in := strings.Repeat(" ", prefixLen) + "🚀hello"
			got := sanitizeSessionName(in)
			if !utf8.ValidString(got) {
				t.Fatalf("prefixLen=%d produced invalid UTF-8: %x", prefixLen, []byte(got))
			}
		}
		// Valid prefix + emoji straddling byte 2048 still yields clean 255 runes.
		in := strings.Repeat("a", 2046) + "🚀"
		got := sanitizeSessionName(in)
		if !utf8.ValidString(got) || got != strings.Repeat("a", maxSessionNameRunes) {
			t.Fatalf("got len=%d valid=%v, want 255 'a' runes", len(got), utf8.ValidString(got))
		}
	})

	t.Run("boundary trailing space avoided at 255th rune", func(t *testing.T) {
		in := strings.Repeat("a", 254) + " b"
		got := sanitizeSessionName(in)
		if got != strings.Repeat("a", 254) {
			t.Fatalf("len=%d trailing=%q, want 254 'a' without trailing space", len(got), got[len(got)-1:])
		}
		inExact := strings.Repeat("a", 253) + " b"
		gotExact := sanitizeSessionName(inExact)
		if utf8.RuneCountInString(gotExact) != 255 || gotExact != inExact {
			t.Fatalf("exact 255-rune title = %q (runes=%d), want %q", gotExact, utf8.RuneCountInString(gotExact), inExact)
		}
	})

	t.Run("multi-megabyte raw input bounded fail-open", func(t *testing.T) {
		huge := strings.Repeat("x", 2<<20)
		got := sanitizeSessionName(huge)
		if got != strings.Repeat("x", maxSessionNameRunes) {
			t.Fatalf("huge input rune count = %d, want %d", utf8.RuneCountInString(got), maxSessionNameRunes)
		}
	})

	t.Run("invalid UTF-8 bytes handled fail-open", func(t *testing.T) {
		got := sanitizeSessionName(string([]byte{0xff, 0xfe, 'O', 'K'}))
		if !utf8.ValidString(got) {
			t.Fatalf("expected valid UTF-8 output, got %x", []byte(got))
		}
		if !strings.HasSuffix(got, "OK") {
			t.Fatalf("got %q, want suffix OK", got)
		}
	})
}

func TestSanitizeSessionName_SecretScrubbing(t *testing.T) {
	// All tokens below are synthetic test fixtures matching high-confidence formats.
	jwtFixture := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "openai sk key",
			in:   "Debug key sk-1234567890abcdef1234 in chat",
			want: "Debug key [REDACTED] in chat",
		},
		{
			name: "sk key with hyphen and underscore",
			in:   "Using sk-proj_1234567890abcdef",
			want: "Using [REDACTED]",
		},
		{
			name: "bearer token",
			in:   "Auth Bearer abcdef0123456789+/== done",
			want: "Auth [REDACTED] done",
		},
		{
			name: "lowercase bearer with tab separator",
			in:   "Auth bearer\tabcdef0123456789 done",
			want: "Auth [REDACTED] done",
		},
		{
			name: "bearer wrapping jwt collapses to single redaction",
			in:   "Header Bearer " + jwtFixture,
			want: "Header [REDACTED]",
		},
		{
			name: "standalone jwt",
			in:   "Inspect " + jwtFixture + " claims",
			want: "Inspect [REDACTED] claims",
		},
		{
			name: "pem private key header",
			in:   "Rotate -----BEGIN PRIVATE KEY----- now",
			want: "Rotate [REDACTED] now",
		},
		{
			name: "pem rsa private key block",
			in:   "Key:\n-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA0000\n-----END RSA PRIVATE KEY-----\nok",
			want: "Key: [REDACTED] ok",
		},
		{
			name: "neatlogs nli token",
			in:   "Key nli_1234567890ab test",
			want: "Key [REDACTED] test",
		},
		{
			name: "neatlogs nlsa token",
			in:   "Key nlsa_1234567890ab",
			want: "Key [REDACTED]",
		},
		{
			name: "neatlogs nloa token",
			in:   "Key nloa_1234567890ab",
			want: "Key [REDACTED]",
		},
		{
			name: "neatlogs nlor token",
			in:   "Key nlor_1234567890ab",
			want: "Key [REDACTED]",
		},
		{
			name: "neatlogs nldc token",
			in:   "Key nldc_1234567890ab",
			want: "Key [REDACTED]",
		},
		{
			name: "neatlogs nlpk token",
			in:   "Key nlpk_1234567890ab",
			want: "Key [REDACTED]",
		},
		{
			name: "neatlogs nlac token",
			in:   "Key nlac_1234567890ab",
			want: "Key [REDACTED]",
		},
		{
			name: "neatlogs nlw token",
			in:   "Key nlw_1234567890ab",
			want: "Key [REDACTED]",
		},
		{
			name: "aws access key id",
			in:   "Deploy AKIA0123456789ABCDEF prod",
			want: "Deploy [REDACTED] prod",
		},
		{
			name: "github ghp token",
			in:   "Repo ghp_1234567890abcdefghij",
			want: "Repo [REDACTED]",
		},
		{
			name: "github gho token",
			in:   "Repo gho_1234567890abcdefghij",
			want: "Repo [REDACTED]",
		},
		{
			name: "github ghu token",
			in:   "Repo ghu_1234567890abcdefghij",
			want: "Repo [REDACTED]",
		},
		{
			name: "github ghs token",
			in:   "Repo ghs_1234567890abcdefghij",
			want: "Repo [REDACTED]",
		},
		{
			name: "github ghr token",
			in:   "Repo ghr_1234567890abcdefghij",
			want: "Repo [REDACTED]",
		},
		{
			name: "bidi control inside secret does not evade scrubber",
			in:   "sk-\u202e1234567890abcdef",
			want: "[REDACTED]",
		},
		{
			name: "non-secret word containing sk- is not falsely redacted",
			in:   "Fix task-1234567890abcdef in billing",
			want: "Fix task-1234567890abcdef in billing",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeSessionName(tc.in)
			if got != tc.want {
				t.Errorf("sanitizeSessionName(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestIdentify_SessionNameResetAndPreservation(t *testing.T) {
	parentCtx := Identify(context.Background(), IdentifyOptions{
		SessionID:   "sess_parent",
		SessionName: "  Parent\tTitle  ",
		EndUserID:   "user_1",
	})
	sid, sname, _, _, _ := sessionIdentityFromContext(parentCtx)
	if sid != "sess_parent" || sname != "Parent Title" {
		t.Fatalf("parent identity = (%q, %q), want (sess_parent, Parent Title)", sid, sname)
	}

	// Changing SessionID without SessionName resets inherited SessionName.
	childCtx := Identify(parentCtx, IdentifyOptions{SessionID: "sess_child"})
	sid, sname, _, _, _ = sessionIdentityFromContext(childCtx)
	if sid != "sess_child" || sname != "" {
		t.Fatalf("child identity = (%q, %q), want (sess_child, \"\")", sid, sname)
	}
	// Original parent context remains immutable.
	_, parentNameAfter, _, _, _ := sessionIdentityFromContext(parentCtx)
	if parentNameAfter != "Parent Title" {
		t.Fatalf("parent session name mutated to %q", parentNameAfter)
	}

	// Changing SessionID with whitespace-only SessionName also clears inherited title.
	childWhitespaceCtx := Identify(parentCtx, IdentifyOptions{
		SessionID:   "sess_child_ws",
		SessionName: "   \t\n  ",
	})
	sid, sname, _, _, _ = sessionIdentityFromContext(childWhitespaceCtx)
	if sid != "sess_child_ws" || sname != "" {
		t.Fatalf("child whitespace identity = (%q, %q), want (sess_child_ws, \"\")", sid, sname)
	}

	// Changing SessionID with explicit SessionName sets the new sanitized title.
	childNamedCtx := Identify(parentCtx, IdentifyOptions{
		SessionID:   "sess_child_named",
		SessionName: "  Child\u202e Title  ",
	})
	sid, sname, _, _, _ = sessionIdentityFromContext(childNamedCtx)
	if sid != "sess_child_named" || sname != "Child Title" {
		t.Fatalf("child named identity = (%q, %q), want (sess_child_named, Child Title)", sid, sname)
	}

	// Updating EndUserID only preserves SessionName.
	endUserOnlyCtx := Identify(parentCtx, IdentifyOptions{EndUserID: "user_2"})
	sid, sname, _, _, _ = sessionIdentityFromContext(endUserOnlyCtx)
	uid, _ := endUserFromContext(endUserOnlyCtx)
	if sid != "sess_parent" || sname != "Parent Title" || uid != "user_2" {
		t.Fatalf("end-user-only identity = (%q, %q, %q), want (sess_parent, Parent Title, user_2)", sid, sname, uid)
	}

	// Re-identifying with the same SessionID and empty SessionName preserves SessionName.
	sameSessionCtx := Identify(parentCtx, IdentifyOptions{
		SessionID: "sess_parent",
		EndUserID: "user_3",
	})
	sid, sname, _, _, _ = sessionIdentityFromContext(sameSessionCtx)
	if sid != "sess_parent" || sname != "Parent Title" {
		t.Fatalf("same-session identity = (%q, %q), want (sess_parent, Parent Title)", sid, sname)
	}

	// Nil context is handled fail-open.
	var nilCtx context.Context
	recoveredCtx := Identify(nilCtx, IdentifyOptions{SessionID: "s_nil", SessionName: "Recovered"})
	sid, sname, _, _, _ = sessionIdentityFromContext(recoveredCtx)
	if sid != "s_nil" || sname != "Recovered" {
		t.Fatalf("nil-ctx identity = (%q, %q), want (s_nil, Recovered)", sid, sname)
	}
}

func TestIdentify_ConcurrentSessionNameIsolation(t *testing.T) {
	sink := tracetest.NewInMemoryExporter()
	client, err := NewClient(context.Background(), Config{WorkflowName: "concurrent-session-name"}, WithExporter(sink))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown(context.Background())

	const workers = 16
	baseCtx := client.Context(context.Background())
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			ctx := Identify(baseCtx, IdentifyOptions{
				SessionID:   fmt.Sprintf("sess_%d", idx),
				SessionName: fmt.Sprintf("  Session\t#%d  ", idx),
			})
			_, _, end := Trace(ctx, fmt.Sprintf("turn_%d", idx))
			end()
		}(i)
	}
	wg.Wait()
	if err := client.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < workers; i++ {
		span := byName(sink, fmt.Sprintf("turn_%d", i))
		if span.Name == "" {
			t.Fatalf("missing span turn_%d", i)
		}
		wantName := fmt.Sprintf("Session #%d", i)
		if got, ok := attrString(span.Attributes, attrs.SessionName); !ok || got != wantName {
			t.Errorf("turn_%d session.name = %q (present %v), want %q", i, got, ok, wantName)
		}
	}
}
