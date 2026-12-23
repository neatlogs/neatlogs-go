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
			name: "controls bidi and zero-width only",
			in:   "\x00\x01\x1f\x7f\u0080\u0085\u009f\u00ad\u061c\u200b\u200c\u200d\u200e\u200f\u202a\u202e\u2060\u2066\u2069\ufeff",
			want: "",
		},
		{
			name: "collapse mixed whitespace runs and trim",
			in:   "  Billing\t\tIssue\r\n  Q4\u00a0\u3000Review  ",
			want: "Billing Issue Q4 Review",
		},
		{
			name: "strip ascii c1 bidi and zero-width controls without merging space-separated words",
			in:   " \x00Hello \u202e\u200b \x07World\x7f\u0080\u0085\u009f\u00ad\u061c\u200b\u200c\u200d\u200e\u200f\u202a\u202b\u202c\u202d\u2060\u2066\u2067\u2068\u2069\ufeff! ",
			want: "Hello World!",
		},
		{
			name: "strip inline control characters",
			in:   "Fix\x00Bug\x1b[31mNow\x7f",
			want: "FixBug[31mNow",
		},
		{
			name: "strip unicode Cf format characters while preserving Mn combining marks",
			in:   "Cafe\u0301\u2061\u2062\u2063\u2064 \u180eResume\u0301\ufff9\ufffa\ufffb\U000e0001\U000e0020\U000e007f",
			want: "Cafe\u0301 Resume\u0301",
		},
		{
			name: "unicode Cf format characters only reduce to empty",
			in:   "\u180e\u2061\u2062\u2063\u2064\ufff9\ufffa\ufffb\U000e0001\U000e0061\U000e007f",
			want: "",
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

	t.Run("4-byte emoji straddling 65536 byte raw ceiling never splits UTF-8", func(t *testing.T) {
		for _, prefixLen := range []int{65533, 65534, 65535, 65536} {
			in := strings.Repeat(" ", prefixLen) + "🚀hello"
			got := sanitizeSessionName(in)
			if !utf8.ValidString(got) {
				t.Fatalf("prefixLen=%d produced invalid UTF-8: %x", prefixLen, []byte(got))
			}
		}
	})

	t.Run("invalid UTF-8 bytes handled fail-open", func(t *testing.T) {
		got := sanitizeSessionName(string([]byte{0xff, 0xfe, 'O', 'K'}))
		if !utf8.ValidString(got) {
			t.Fatalf("expected valid UTF-8 output, got %x", []byte(got))
		}
		if got != "OK" {
			t.Fatalf("got %q, want %q", got, "OK")
		}
	})
}

func TestSanitizeSessionName_SecretScrubbing(t *testing.T) {
	// All tokens below are synthetic test fixtures matching high-confidence formats.
	// PEM banners are assembled at runtime to avoid static literal key headers in source.
	pemBegin := "-----BEGIN "
	pemEnd := "-----END "
	jwtFixture := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"
	longJWTFixture := "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCIsImtpZCI6InRlc3Qta2V5LTEifQ." +
		strings.Repeat("eyJzdWIiOiIxMjM0NTY3ODkwIiwicm9sZSI6ImFkbWluIn0", 5) + "." +
		strings.Repeat("AbCdEf0123456789_-", 5) // >350 runes
	twoSegmentJWTFixture := "eyJhbGciOiJub25lIn0.eyJzdWIiOiIxMjM0NTY3ODkwIiwicm9sZSI6ImFkbWluIn0"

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
			name: "real-length over-300-rune jwt",
			in:   "Auth " + longJWTFixture + " ok",
			want: "Auth [REDACTED] ok",
		},
		{
			name: "two-segment jwt",
			in:   "Unsigned " + twoSegmentJWTFixture + " token",
			want: "Unsigned [REDACTED] token",
		},
		{
			name: "unclosed pem private key redacts through end of string",
			in:   "Rotate " + pemBegin + "PRIVATE KEY-----\nMIIEpAIBAAKCAQEA0000secretscalar",
			want: "Rotate [REDACTED]",
		},
		{
			name: "truncated pem private key header redacts through end of string",
			in:   "Prefix " + pemBegin + "EC PRIVATE",
			want: "Prefix [REDACTED]",
		},
		{
			name: "prefixed unclosed ec pem key over 255 runes redacts entire body",
			in:   strings.Repeat("a", 40) + " " + pemBegin + "EC PRIVATE KEY-----\n" + strings.Repeat("MHcCAQEEIP0123456789abcdefABCDEF\n", 10),
			want: strings.Repeat("a", 40) + " [REDACTED]",
		},
		{
			name: "pem rsa private key block with closing banner preserves trailing text",
			in:   "Key:\n" + pemBegin + "RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA0000\n" + pemEnd + "RSA PRIVATE KEY-----\nok",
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
			name: "aws AKIA access key id",
			in:   "Deploy AKIA0123456789ABCDEF prod",
			want: "Deploy [REDACTED] prod",
		},
		{
			name: "aws ASIA temporary access key id",
			in:   "Deploy ASIA0123456789ABCDEF prod",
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
			name: "github fine-grained pat token",
			in:   "Repo github_pat_11ABCDEFG0123456789_abcdefghij0123456789",
			want: "Repo [REDACTED]",
		},
		{
			name: "slack bot token",
			in:   "Notify xoxb-1234567890-1234567890-abcdef",
			want: "Notify [REDACTED]",
		},
		{
			name: "slack user token",
			in:   "Notify xoxp-1234567890-abcdef",
			want: "Notify [REDACTED]",
		},
		{
			name: "slack app token",
			in:   "Notify xoxa-2-1234567890-abcdef",
			want: "Notify [REDACTED]",
		},
		{
			name: "bidi control inside secret does not evade scrubber",
			in:   "sk-\u202e1234567890abcdef",
			want: "[REDACTED]",
		},
		{
			name: "zero-width space U+200B inside secret does not evade scrubber",
			in:   "Key sk-\u200b1234567890abcdef and nli_\u200b1234567890ab and ASIA\u200b0123456789ABCDEF",
			want: "Key [REDACTED] and [REDACTED] and [REDACTED]",
		},
		{
			name: "unicode Cf format characters inside secrets do not evade scrubber",
			in:   "Keys sk-\u2061123456\u20627890ab\u2063cd\u2064ef and nli_\u180e123456\ufff97890\ufffaab\ufffb and AKIA\U000e00010123456789\U000e007fABCDEF",
			want: "Keys [REDACTED] and [REDACTED] and [REDACTED]",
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

func TestSanitizeSessionName_BoundaryStraddlingAndPaddingSecrets(t *testing.T) {
	prefix240 := strings.Repeat("a", 240)
	wantPrefix240 := prefix240 + " [REDACTED]"

	t.Run("secrets straddling rune 255 are scrubbed before truncation", func(t *testing.T) {
		secrets := []struct {
			name   string
			secret string
			leak   string
		}{
			{name: "sk", secret: "sk-1234567890abcdef1234", leak: "sk-123"},
			{name: "nli", secret: "nli_1234567890abcdef", leak: "nli_123"},
			{name: "AKIA", secret: "AKIA0123456789ABCDEF", leak: "AKIA012"},
			{name: "ASIA", secret: "ASIA0123456789ABCDEF", leak: "ASIA012"},
			{name: "ghp", secret: "ghp_1234567890abcdefghij", leak: "ghp_123"},
			{name: "github_pat", secret: "github_pat_11ABCDEFG_0123456789abcdef", leak: "github_pat"},
			{name: "slack", secret: "xoxb-1234567890-abcdef", leak: "xoxb-123"},
			{name: "Bearer", secret: "Bearer abcdef0123456789+/==", leak: "abcdef01"},
		}
		for _, tc := range secrets {
			t.Run(tc.name, func(t *testing.T) {
				got := sanitizeSessionName(prefix240 + " " + tc.secret)
				if got != wantPrefix240 {
					t.Fatalf("got %q (len=%d), want %q", got, utf8.RuneCountInString(got), wantPrefix240)
				}
				if strings.Contains(got, tc.leak) {
					t.Fatalf("output leaked secret fragment %q: %q", tc.leak, got)
				}
				if utf8.RuneCountInString(got) > maxSessionNameRunes {
					t.Fatalf("rune count %d exceeds %d", utf8.RuneCountInString(got), maxSessionNameRunes)
				}
			})
		}
	})

	t.Run("over 2048 bytes of leading NUL control and whitespace padding before secret", func(t *testing.T) {
		for _, pad := range []struct {
			name string
			raw  string
		}{
			{name: "3000 NUL bytes", raw: strings.Repeat("\x00", 3000) + "sk-1234567890abcdef"},
			{name: "3000 mixed controls and spaces", raw: strings.Repeat("\x00\x1f \t\u200b\u202e", 600) + "Title ghp_1234567890abcdefghij"},
			{name: "65530 NUL bytes straddling 65536 raw ceiling", raw: strings.Repeat("\x00", 65530) + "sk-1234567890abcdef"},
		} {
			t.Run(pad.name, func(t *testing.T) {
				got := sanitizeSessionName(pad.raw)
				if !strings.Contains(got, redactedSessionToken) {
					t.Fatalf("expected redaction, got %q", got)
				}
				if strings.Contains(got, "sk-") || strings.Contains(got, "ghp_") || strings.Contains(got, "1234567890") {
					t.Fatalf("leaked secret fragment in %q", got)
				}
			})
		}
	})

	t.Run("oversized JWT over 1600 runes starting at rune 0 is scrubbed", func(t *testing.T) {
		hugeJWT := "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9." +
			strings.Repeat("eyJzdWIiOiIxMjM0NTY3ODkwIn0", 65) + ".signature123456"
		got := sanitizeSessionName(hugeJWT)
		if got != redactedSessionToken {
			t.Fatalf("got %q, want %q", got, redactedSessionToken)
		}
	})

	t.Run("truncated trailing partial token after rune 0 is dropped", func(t *testing.T) {
		in := "SafeTitle " + strings.Repeat("Z", maxSessionNameCleanedRunes+maxSessionNameTokenExtRunes+50)
		got := sanitizeSessionName(in)
		if got != "SafeTitle" {
			t.Fatalf("got %q, want %q", got, "SafeTitle")
		}
	})

	t.Run("trailing token padded with >4096 NULs past raw ceiling is dropped", func(t *testing.T) {
		in := "SafeTitle sk-" + strings.Repeat("\x00", maxSessionNameRawBytes+maxSessionNameTokenExtBytes+100) + "1234567890abcdef"
		got := sanitizeSessionName(in)
		if got != "SafeTitle" {
			t.Fatalf("got %q, want %q", got, "SafeTitle")
		}
	})

	t.Run("first token byte-padded secrets at tokenStart 0 return empty without leaking prefix", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
		}{
			{
				name: "sk prefix + NUL byte padding",
				raw:  "sk-1234567890abcde" + strings.Repeat("\x00", maxSessionNameRawBytes+maxSessionNameTokenExtBytes+100) + "f",
			},
			{
				name: "AKIA prefix + NUL byte padding",
				raw:  "AKIA0123456789ABCDE" + strings.Repeat("\x00", maxSessionNameRawBytes+maxSessionNameTokenExtBytes+100) + "F",
			},
			{
				name: "leading spaces + ghp prefix + zero-width space padding",
				raw:  strings.Repeat(" ", 65530) + "ghp_1234567890abcdefghi" + strings.Repeat("\u200b", 1500) + "j",
			},
			{
				name: "sk prefix + bidi control padding",
				raw:  "sk-1234567890abcde" + strings.Repeat("\u202e", 25000) + "f",
			},
			{
				name: "sk prefix + invalid UTF-8 byte padding",
				raw:  "sk-1234567890abcde" + strings.Repeat("\xff", maxSessionNameRawBytes+maxSessionNameTokenExtBytes+100) + "f",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := sanitizeSessionName(tc.raw)
				if got != "" {
					t.Fatalf("got %q, want empty string (zero secret prefix leaked)", got)
				}
			})
		}
	})

	t.Run("first token printable non-secret space-free overflow retains 255 runes fail-open", func(t *testing.T) {
		asciiHuge := strings.Repeat("a", 2<<20)
		if got := sanitizeSessionName(asciiHuge); got != strings.Repeat("a", maxSessionNameRunes) {
			t.Fatalf("ascii huge rune count = %d, want %d", utf8.RuneCountInString(got), maxSessionNameRunes)
		}
		emojiHuge := strings.Repeat("🚀", 2000)
		if got := sanitizeSessionName(emojiHuge); got != strings.Repeat("🚀", maxSessionNameRunes) {
			t.Fatalf("emoji huge rune count = %d, want %d", utf8.RuneCountInString(got), maxSessionNameRunes)
		}
		// A secret starting at rune 0 inside an oversized printable token still matches and scrubs.
		secretHuge := "sk-" + strings.Repeat("a", 2000)
		if got := sanitizeSessionName(secretHuge); got != redactedSessionToken {
			t.Fatalf("secret huge = %q, want %q", got, redactedSessionToken)
		}
	})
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

	// Whitespace-only SessionName with unchanged or empty SessionID is ignored,
	// preserving prevSessionName consistently with SessionFeatureName/EntryPoint.
	sameSessionWS := Identify(parentCtx, IdentifyOptions{
		SessionID:   "sess_parent",
		SessionName: "   \t\u200b  ",
	})
	sid, sname, _, _, _ = sessionIdentityFromContext(sameSessionWS)
	if sid != "sess_parent" || sname != "Parent Title" {
		t.Fatalf("same-session whitespace identity = (%q, %q), want (sess_parent, Parent Title)", sid, sname)
	}

	emptySessionWS := Identify(parentCtx, IdentifyOptions{
		SessionName: "   \n  ",
		EndUserID:   "user_4",
	})
	sid, sname, _, _, _ = sessionIdentityFromContext(emptySessionWS)
	if sid != "sess_parent" || sname != "Parent Title" {
		t.Fatalf("empty-session whitespace identity = (%q, %q), want (sess_parent, Parent Title)", sid, sname)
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
