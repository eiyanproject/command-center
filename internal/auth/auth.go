// Package auth: argon2id passwords, TOTP with replay protection, in-memory
// sessions with idle/absolute timeouts, step-up, CSRF tokens, login throttling.
package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/hotp"
	"golang.org/x/crypto/argon2"
)

// ---- passwords ----

const (
	argonT, argonM, argonP = 3, 32 * 1024, 2
)

func HashPassword(pw string) (string, error) {
	if len(pw) < 12 {
		return "", errors.New("password must be at least 12 characters")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	h := argon2.IDKey([]byte(pw), salt, argonT, argonM, argonP, 32)
	return fmt.Sprintf("argon2id$%d$%d$%d$%s$%s", argonT, argonM, argonP,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(h)), nil
}

// DummyVerify burns comparable time when the user does not exist.
func DummyVerify(pw string) {
	argon2.IDKey([]byte(pw), make([]byte, 16), argonT, argonM, argonP, 32)
}

func CheckPassword(encoded, pw string) bool {
	p := strings.Split(encoded, "$")
	if len(p) != 6 || p[0] != "argon2id" {
		return false
	}
	var t, m, par uint32
	if _, err := fmt.Sscanf(p[1]+" "+p[2]+" "+p[3], "%d %d %d", &t, &m, &par); err != nil {
		return false
	}
	salt, e1 := base64.RawStdEncoding.DecodeString(p[4])
	want, e2 := base64.RawStdEncoding.DecodeString(p[5])
	if e1 != nil || e2 != nil || m > 256*1024 || t > 10 || par > 8 {
		return false
	}
	got := argon2.IDKey([]byte(pw), salt, t, m, uint8(par), uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// ---- TOTP ----

const totpPeriod = 30

// NewTOTPSecret returns a base32 secret and its otpauth URI.
func NewTOTPSecret(issuer, account string) (secret, uri string, err error) {
	b := make([]byte, 20)
	if _, err = rand.Read(b); err != nil {
		return
	}
	secret = strings.TrimRight(base32(b), "=")
	uri = fmt.Sprintf("otpauth://totp/%s:%s?secret=%s&issuer=%s&algorithm=SHA1&digits=6&period=30", issuer, account, secret, issuer)
	return
}

func base32(b []byte) string {
	const a = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
	var out strings.Builder
	var buf, bits uint
	for _, c := range b {
		buf = buf<<8 | uint(c)
		bits += 8
		for bits >= 5 {
			out.WriteByte(a[(buf>>(bits-5))&31])
			bits -= 5
		}
	}
	if bits > 0 {
		out.WriteByte(a[(buf<<(5-bits))&31])
	}
	return out.String()
}

// VerifyTOTP checks code against now±1 step and returns the matching step so the
// caller can reject replays. ok=false when nothing matches.
func VerifyTOTP(secret, code string, now time.Time) (step int64, ok bool) {
	if len(code) != 6 {
		return 0, false
	}
	cur := now.Unix() / totpPeriod
	for _, s := range []int64{cur, cur - 1, cur + 1} {
		want, err := hotp.GenerateCodeCustom(secret, uint64(s), hotp.ValidateOpts{Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
		if err == nil && subtle.ConstantTimeCompare([]byte(want), []byte(code)) == 1 {
			return s, true
		}
	}
	return 0, false
}

// CodeAt is for tests and the CLI: the valid code at time t.
func CodeAt(secret string, t time.Time) string {
	c, _ := hotp.GenerateCodeCustom(secret, uint64(t.Unix()/totpPeriod), hotp.ValidateOpts{Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
	return c
}

// ---- tokens ----

func RandToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// ---- login throttle ----

type Throttle struct {
	mu       sync.Mutex
	fails    map[string][]time.Time
	lockedTo map[string]time.Time
	Max      int
	Window   time.Duration
	Lock     time.Duration
	now      func() time.Time
}

func NewThrottle() *Throttle {
	return &Throttle{fails: map[string][]time.Time{}, lockedTo: map[string]time.Time{}, Max: 5, Window: 10 * time.Minute, Lock: 15 * time.Minute, now: time.Now}
}

// Allowed reports whether key may attempt a login.
func (t *Throttle) Allowed(key string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.now().Before(t.lockedTo[key])
}

func (t *Throttle) Fail(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := t.now()
	keep := t.fails[key][:0]
	for _, f := range t.fails[key] {
		if n.Sub(f) < t.Window {
			keep = append(keep, f)
		}
	}
	keep = append(keep, n)
	t.fails[key] = keep
	if len(keep) >= t.Max {
		t.lockedTo[key] = n.Add(t.Lock)
		delete(t.fails, key)
	}
}

func (t *Throttle) Success(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.fails, key)
}

// ---- sessions ----

type Session struct {
	ID        string
	User      string
	UserID    int64
	CSRF      string
	Created   time.Time
	LastSeen  time.Time
	StepUpTil time.Time
	IP        string
}

type Sessions struct {
	mu      sync.Mutex
	m       map[string]*Session
	pending map[string]pending // password ok, waiting for TOTP
	tickets map[string]ticket  // one-time websocket tickets
	Idle    time.Duration
	Abs     time.Duration
	now     func() time.Time
}

type pending struct {
	user   string
	userID int64
	exp    time.Time
	ip     string
}

type ticket struct {
	sid string
	exp time.Time
}

func NewSessions(idle, abs time.Duration) *Sessions {
	return &Sessions{m: map[string]*Session{}, pending: map[string]pending{}, tickets: map[string]ticket{}, Idle: idle, Abs: abs, now: time.Now}
}

// SetClock replaces the time source (tests, and so the server and sessions agree).
func (s *Sessions) SetClock(f func() time.Time) { s.mu.Lock(); s.now = f; s.mu.Unlock() }

func (s *Sessions) NewPending(user string, uid int64, ip string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := RandToken(24)
	s.pending[t] = pending{user, uid, s.now().Add(5 * time.Minute), ip}
	return t
}

// TakePending consumes a login ticket (one TOTP attempt per password check).
func (s *Sessions) TakePending(t string) (user string, uid int64, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, found := s.pending[t]
	delete(s.pending, t)
	if !found || s.now().After(p.exp) {
		return "", 0, false
	}
	return p.user, p.userID, true
}

func (s *Sessions) Create(user string, uid int64, ip string) *Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.now()
	ss := &Session{ID: RandToken(32), User: user, UserID: uid, CSRF: RandToken(24), Created: n, LastSeen: n, IP: ip}
	s.m[ss.ID] = ss
	return ss
}

// Get returns a live session and refreshes its idle timer.
func (s *Sessions) Get(id string) (*Session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, ok := s.m[id]
	if !ok {
		return nil, false
	}
	n := s.now()
	if n.Sub(ss.LastSeen) > s.Idle || n.Sub(ss.Created) > s.Abs {
		delete(s.m, id)
		return nil, false
	}
	ss.LastSeen = n
	cp := *ss
	return &cp, true
}

func (s *Sessions) StepUp(id string, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ss, ok := s.m[id]; ok {
		ss.StepUpTil = s.now().Add(d)
	}
}

func (s *Sessions) Destroy(id string) { s.mu.Lock(); delete(s.m, id); s.mu.Unlock() }

// NewTicket makes a one-time, 30 s websocket ticket bound to a session.
func (s *Sessions) NewTicket(sid string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := RandToken(24)
	s.tickets[t] = ticket{sid, s.now().Add(30 * time.Second)}
	return t
}

func (s *Sessions) UseTicket(t string) (*Session, bool) {
	s.mu.Lock()
	tk, ok := s.tickets[t]
	delete(s.tickets, t)
	s.mu.Unlock()
	if !ok || s.now().After(tk.exp) {
		return nil, false
	}
	return s.Get(tk.sid)
}

// SteppedUp reports whether the session has a valid step-up window.
func (ss *Session) SteppedUp(now time.Time) bool { return now.Before(ss.StepUpTil) }
