package remote

import (
	"strings"
	"testing"
	"time"
)

func TestQuoteNeutralisesShellMetacharacters(t *testing.T) {
	cases := map[string]string{
		"nginx":       "'nginx'",
		"a b":         "'a b'",
		"x; rm -rf /": "'x; rm -rf /'",
		"it's":        `'it'\''s'`,
		"$(id)":       "'$(id)'",
		"":            "''",
	}
	for in, want := range cases {
		if got := Quote(in); got != want {
			t.Errorf("Quote(%q)=%s want %s", in, got, want)
		}
	}
}

func TestCommandLine(t *testing.T) {
	got, err := CommandLine(Request{Kind: "pct", VMID: 116, Argv: []string{"systemctl", "restart", "x; reboot"}})
	if err != nil || got != "pct exec 116 -- 'systemctl' 'restart' 'x; reboot'" {
		t.Fatalf("%q %v", got, err)
	}
	got, _ = CommandLine(Request{Kind: "qm", VMID: 101, Timeout: 60 * time.Second, Argv: []string{"uptime"}})
	if got != "qm guest exec 101 --timeout 60 -- 'uptime'" {
		t.Fatal(got)
	}
	got, _ = CommandLine(Request{Kind: "host", Argv: []string{"pvecm", "expected", "1"}})
	if got != "'pvecm' 'expected' '1'" {
		t.Fatal(got)
	}
	if _, err := CommandLine(Request{Kind: "pct", VMID: 1}); err == nil {
		t.Fatal("empty argv must fail")
	}
	if _, err := CommandLine(Request{Kind: "weird", Argv: []string{"x"}}); err == nil {
		t.Fatal("unknown kind must fail")
	}
}

func TestParseQMGuestExec(t *testing.T) {
	o, e, c, err := ParseQMGuestExec([]byte(`{"exited":1,"exitcode":2,"out-data":"hi\n","err-data":"bad\n"}`))
	if err != nil || o != "hi\n" || e != "bad\n" || c != 2 {
		t.Fatal(o, e, c, err)
	}
	if _, _, c, err := ParseQMGuestExec([]byte(`{"exited":0}`)); err == nil || c != -1 {
		t.Fatal("unfinished command must be an error")
	}
	if _, _, _, err := ParseQMGuestExec([]byte(`nope`)); err == nil {
		t.Fatal("non-JSON must be an error")
	}
	if !strings.Contains(Quote("a'b"), `'\''`) {
		t.Fatal("quote escape")
	}
}
