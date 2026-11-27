package auth

import (
	"strings"
	"testing"
	"time"
)

func TestPasswordHashing(t *testing.T) {
	if _, err := HashPassword("short"); err == nil {
		t.Fatal("short password must be refused")
	}
	h, err := HashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(h, "correct") || !strings.HasPrefix(h, "argon2id$") {
		t.Fatalf("bad hash %s", h)
	}
	if !CheckPassword(h, "correct horse battery") || CheckPassword(h, "wrong horse battery") {
		t.Fatal("verify wrong")
	}
	if CheckPassword("garbage", "x") || CheckPassword("argon2id$99$99999999$9$a$b", "x") {
		t.Fatal("malformed hashes must fail closed")
	}
}

func TestTOTPWindowAndReplay(t *testing.T) {
	secret, uri, err := NewTOTPSecret("cc", "me")
	if err != nil || !strings.Contains(uri, secret) {
		t.Fatal(err, uri)
	}
	now := time.Unix(1_800_000_000, 0)
	code := CodeAt(secret, now)
	step, ok := VerifyTOTP(secret, code, now)
	if !ok {
		t.Fatal("current code must verify")
	}
	if _, ok := VerifyTOTP(secret, code, now.Add(30*time.Second)); !ok {
		t.Fatal("±1 step skew must verify")
	}
	if _, ok := VerifyTOTP(secret, code, now.Add(5*time.Minute)); ok {
		t.Fatal("old code must fail")
	}
	if _, ok := VerifyTOTP(secret, "000000", now); ok && code != "000000" {
		t.Fatal("wrong code accepted")
	}
	if step != now.Unix()/30 {
		t.Fatalf("step %d", step)
	}
}

func TestThrottleLocksAfterFive(t *testing.T) {
	th := NewThrottle()
	for i := 0; i < 4; i++ {
		th.Fail("ip")
		if !th.Allowed("ip") {
			t.Fatalf("locked too early at %d", i)
		}
	}
	th.Fail("ip")
	if th.Allowed("ip") {
		t.Fatal("must be locked after 5 failures")
	}
	if !th.Allowed("other") {
		t.Fatal("other keys unaffected")
	}
}

func TestSessionTimeoutsAndStepUp(t *testing.T) {
	now := time.Unix(1000, 0)
	s := NewSessions(10*time.Minute, time.Hour)
	s.now = func() time.Time { return now }
	ss := s.Create("me", 1, "1.1.1.1")
	if _, ok := s.Get(ss.ID); !ok {
		t.Fatal("fresh session")
	}
	s.StepUp(ss.ID, 5*time.Minute)
	g, _ := s.Get(ss.ID)
	if !g.SteppedUp(now) || g.SteppedUp(now.Add(6*time.Minute)) {
		t.Fatal("step-up window wrong")
	}
	now = now.Add(11 * time.Minute)
	if _, ok := s.Get(ss.ID); ok {
		t.Fatal("idle timeout")
	}
	ss2 := s.Create("me", 1, "x")
	for i := 0; i < 7; i++ { // keep it active past the absolute limit
		now = now.Add(9 * time.Minute)
		s.Get(ss2.ID)
	}
	if _, ok := s.Get(ss2.ID); ok {
		t.Fatal("absolute timeout")
	}
}

func TestTicketsAreOneTime(t *testing.T) {
	s := NewSessions(time.Hour, time.Hour)
	ss := s.Create("me", 1, "x")
	tk := s.NewTicket(ss.ID)
	if _, ok := s.UseTicket(tk); !ok {
		t.Fatal("first use")
	}
	if _, ok := s.UseTicket(tk); ok {
		t.Fatal("second use must fail")
	}
	p := s.NewPending("me", 1, "x")
	if _, _, ok := s.TakePending(p); !ok {
		t.Fatal("pending")
	}
	if _, _, ok := s.TakePending(p); ok {
		t.Fatal("pending is one-shot")
	}
}
