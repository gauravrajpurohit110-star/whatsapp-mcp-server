package util

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"regexp"
	"strings"
	"unicode"
)

var (
	NonDigitsRegex = regexp.MustCompile(`\D`)
	likeEscaper    = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
)

// EscapeLike escapes SQL LIKE wildcards (\, %, _) for use with ESCAPE '\'.
func EscapeLike(s string) string {
	return likeEscaper.Replace(s)
}

// StripADDevice removes WhatsApp multi-device AD suffixes (e.g. ":1") from JIDs
// such as "15551234567:1@s.whatsapp.net" -> "15551234567@s.whatsapp.net".
// Plain strings containing non-numeric text after ":" (e.g. contact names) are returned unchanged.
func StripADDevice(target string) string {
	trimmed := strings.TrimSpace(target)
	if at := strings.IndexByte(trimmed, '@'); at != -1 {
		user := trimmed[:at]
		server := trimmed[at:]
		if colon := strings.IndexByte(user, ':'); colon != -1 {
			if isAllASCIIDigits(user[colon+1:]) {
				user = user[:colon]
			}
		}
		return user + server
	}
	if colon := strings.IndexByte(trimmed, ':'); colon != -1 {
		after := trimmed[colon+1:]
		if after != "" && isAllASCIIDigits(after) && isAllASCIIDigits(trimmed[:colon]) {
			return trimmed[:colon]
		}
	}
	return trimmed
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// NormalizePhone strips AD suffixes, domain suffixes, and non-digits.
// For 10-digit local numbers without an explicit @s.whatsapp.net domain, it prepends
// WHATSAPP_DEFAULT_COUNTRY_CODE only when explicitly set.
func NormalizePhone(phone string) string {
	stripped := StripADDevice(phone)
	hasExplicitDomain := strings.Contains(strings.ToLower(stripped), "@s.whatsapp.net")
	if at := strings.IndexByte(stripped, '@'); at != -1 {
		stripped = stripped[:at]
	}
	clean := NonDigitsRegex.ReplaceAllString(stripped, "")
	if len(clean) == 10 && !hasExplicitDomain {
		if envCC, ok := os.LookupEnv("WHATSAPP_DEFAULT_COUNTRY_CODE"); ok {
			cc := NonDigitsRegex.ReplaceAllString(envCC, "")
			if cc != "" {
				clean = cc + clean
			}
		}
	}
	return clean
}

// IsSpecialJID returns true for group, broadcast, status, and newsletter JIDs.
func IsSpecialJID(target string) bool {
	lower := strings.ToLower(strings.TrimSpace(target))
	return strings.HasSuffix(lower, "@g.us") ||
		strings.HasSuffix(lower, "@newsletter") ||
		lower == "status@broadcast" ||
		strings.HasSuffix(lower, "@broadcast")
}

// IsGroupJID returns true for WhatsApp group JIDs (@g.us).
func IsGroupJID(target string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(target)), "@g.us")
}

// IsLIDJID returns true for WhatsApp LID JIDs (@lid).
func IsLIDJID(target string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(target)), "@lid")
}

// IsPhoneLike returns true when target looks like a phone number or @s.whatsapp.net JID (including AD :device).
func IsPhoneLike(target string) bool {
	trimmed := StripADDevice(target)
	if trimmed == "" || IsSpecialJID(trimmed) || IsLIDJID(trimmed) {
		return false
	}
	lower := strings.ToLower(trimmed)
	if idx := strings.Index(lower, "@s.whatsapp.net"); idx != -1 {
		trimmed = trimmed[:idx]
	} else if strings.Contains(trimmed, "@") {
		return false
	}
	for _, r := range trimmed {
		if (r < '0' || r > '9') && r != '+' && r != '-' && r != ' ' && r != '(' && r != ')' {
			return false
		}
	}
	return len(NonDigitsRegex.ReplaceAllString(trimmed, "")) >= 7
}

// NewShortID returns a random prefixed identifier (e.g. "lst_a1b2c3d4").
func NewShortID(prefix string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%s_%s", prefix, hex.EncodeToString(b))
}

// ClampLimit returns def when val <= 0, max when val > max, and val otherwise.
func ClampLimit(val, def, max int) int {
	if val <= 0 {
		return def
	}
	if val > max {
		return max
	}
	return val
}

// SanitizeDisplayText strips Unicode bidirectional override/isolate controls and
// non-printing control characters (preserving '\n' and '\t') to prevent UI spoofing.
func SanitizeDisplayText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\u200E' || r == '\u200F' || r == '\u061C':
			continue
		case r >= '\u202A' && r <= '\u202E':
			continue
		case r >= '\u2066' && r <= '\u2069':
			continue
		case unicode.IsControl(r) && r != '\n' && r != '\t':
			continue
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
