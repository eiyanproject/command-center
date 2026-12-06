package main

import (
	"strings"
	"testing"
)

// adduser prints a link, not a QR code: the help must say how to type the
// key in, and show the key on its own so nobody has to cut it out of the link.
func TestTOTPSetupText(t *testing.T) {
	var b strings.Builder
	writeTOTPSetup(&b, "ccuser", "ABCDEFGH234567", "otpauth://totp/CommandCenter:ccuser?secret=ABCDEFGH234567&issuer=CommandCenter")
	out := b.String()
	for _, want := range []string{"Enter a setup key", "\n  ABCDEFGH234567\n", "otpauth://totp/", "shown once"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(strings.ToLower(out), "scan") {
		t.Errorf("mentions scanning, but there is no QR code:\n%s", out)
	}
}
