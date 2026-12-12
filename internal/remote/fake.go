package remote

import (
	"context"
	"io"
	"strings"
	"sync"
	"time"
)

// Fake is an in-memory Executor for tests and `CC_DEMO=1`: it never opens a network
// connection. Commands containing "fail" exit 3, "sleep" block until cancelled.
type Fake struct {
	mu     sync.Mutex
	Calls  []Request
	Active int
	Peak   int
	Delay  time.Duration
	// Barrier > 0 makes every Run wait (max 3 s) until that many are running at once:
	// a deterministic way to prove real parallelism in tests.
	Barrier int
}

func (f *Fake) Run(ctx context.Context, r Request, out func(string, []byte)) (int, error) {
	f.mu.Lock()
	f.Calls = append(f.Calls, r)
	f.Active++
	if f.Active > f.Peak {
		f.Peak = f.Active
	}
	f.mu.Unlock()
	defer func() { f.mu.Lock(); f.Active--; f.mu.Unlock() }()
	if f.Barrier > 0 {
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
			f.mu.Lock()
			a := f.Active
			f.mu.Unlock()
			if a >= f.Barrier {
				break
			}
		}
	}
	line := strings.Join(r.Argv, " ")
	out("stdout", []byte("ran: "+line+"\n"))
	if f.Delay > 0 {
		select {
		case <-time.After(f.Delay):
		case <-ctx.Done():
			return -1, ctx.Err()
		}
	}
	switch {
	case strings.Contains(line, "sleep"):
		<-ctx.Done()
		return -1, ctx.Err()
	case strings.Contains(line, "unreachable"):
		return -1, io.ErrUnexpectedEOF
	case strings.Contains(line, "fail"):
		out("stderr", []byte("boom\n"))
		return 3, nil
	}
	return 0, nil
}

func (f *Fake) OpenPTY(ctx context.Context, r Request, cols, rows int) (PTY, error) {
	pr, pw := io.Pipe()
	p := &echoPTY{pr: pr, pw: pw}
	return p, nil
}

// echoPTY echoes whatever is written, upper-cased.
type echoPTY struct {
	pr *io.PipeReader
	pw *io.PipeWriter
}

func (p *echoPTY) Read(b []byte) (int, error) { return p.pr.Read(b) }
func (p *echoPTY) Write(b []byte) (int, error) {
	go func() { _, _ = p.pw.Write([]byte(strings.ToUpper(string(b)))) }()
	return len(b), nil
}
func (p *echoPTY) Close() error                { p.pw.Close(); p.pr.Close(); return nil }
func (p *echoPTY) Resize(cols, rows int) error { return nil }
