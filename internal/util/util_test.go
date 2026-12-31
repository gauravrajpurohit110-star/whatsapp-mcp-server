package util

import "testing"

func TestStripADDevice(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"15551234567:1@s.whatsapp.net", "15551234567@s.whatsapp.net"},
		{"15551234567:42@s.whatsapp.net", "15551234567@s.whatsapp.net"},
		{"1234567890:3@lid", "1234567890@lid"},
		{"15551234567:2", "15551234567"},
		{"Bob: Work", "Bob: Work"},
		{"120363000000000001@g.us", "120363000000000001@g.us"},
		{"  +1 (555) 123-4567  ", "+1 (555) 123-4567"},
	}
	for _, tc := range cases {
		if got := StripADDevice(tc.in); got != tc.want {
			t.Errorf("StripADDevice(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNormalizePhoneRespectsEnvCountryCode(t *testing.T) {
	t.Setenv("WHATSAPP_DEFAULT_COUNTRY_CODE", "")
	if got := NormalizePhone("2125551234"); got != "2125551234" {
		t.Fatalf("expected no implicit country code prefix, got %q", got)
	}
	if got := NormalizePhone("15551234567:3@s.whatsapp.net"); got != "15551234567" {
		t.Fatalf("expected AD device stripped before normalizing, got %q", got)
	}
	t.Setenv("WHATSAPP_DEFAULT_COUNTRY_CODE", "91")
	if got := NormalizePhone("9876543210"); got != "919876543210" {
		t.Fatalf("expected explicit country code 91 applied, got %q", got)
	}
	if got := NormalizePhone("6512345678@s.whatsapp.net"); got != "6512345678" {
		t.Fatalf("explicit 10-digit @s.whatsapp.net JID must not receive default country code, got %q", got)
	}
}

func TestIsPhoneLike(t *testing.T) {
	if !IsPhoneLike("15551234567:2@s.whatsapp.net") {
		t.Fatal("expected AD @s.whatsapp.net JID to be phone-like")
	}
	if !IsPhoneLike("+1 (555) 123-4567") {
		t.Fatal("expected formatted phone number to be phone-like")
	}
	for _, nonPhone := range []string{"120363000000000001@g.us", "1234567@lid", "status@broadcast", "123@newsletter", "Alice 1234567"} {
		if IsPhoneLike(nonPhone) {
			t.Errorf("expected %q NOT to be phone-like", nonPhone)
		}
	}
}

func TestClampLimitAndEscapeLike(t *testing.T) {
	if got := ClampLimit(0, 20, 200); got != 20 {
		t.Fatalf("ClampLimit(0) = %d, want 20", got)
	}
	if got := ClampLimit(-5, 20, 200); got != 20 {
		t.Fatalf("ClampLimit(-5) = %d, want 20", got)
	}
	if got := ClampLimit(500, 20, 200); got != 200 {
		t.Fatalf("ClampLimit(500) = %d, want 200", got)
	}
	if got := EscapeLike(`100%_a\b`); got != `100\%\_a\\b` {
		t.Fatalf("EscapeLike = %q", got)
	}
}

func TestSanitizeDisplayText(t *testing.T) {
	spoof := "Alice\u202Efdp.exe\u202C\x00\x07\nLine2\tOK"
	want := "Alicefdp.exe\nLine2\tOK"
	if got := SanitizeDisplayText(spoof); got != want {
		t.Fatalf("SanitizeDisplayText = %q, want %q", got, want)
	}
}
