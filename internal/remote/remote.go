// Package remote runs commands on Proxmox nodes over SSH: `pct exec` inside an
// LXC, `qm guest exec` inside a VM, or directly on the node. Host keys are pinned
// from known_hosts; unknown or changed keys are rejected.
package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// Request describes one command. Kind: pct | qm | host.
type Request struct {
	Kind    string
	Node    string
	VMID    int
	Argv    []string
	Timeout time.Duration
}

type Executor interface {
	// Run streams output through out and returns the exit code. A non-nil error
	// with exit == -1 means the command could not be run at all.
	Run(ctx context.Context, r Request, out func(stream string, p []byte)) (exit int, err error)
	OpenPTY(ctx context.Context, r Request, cols, rows int) (PTY, error)
}

type PTY interface {
	io.ReadWriteCloser
	Resize(cols, rows int) error
}

// Quote single-quotes one argument for a POSIX shell.
func Quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func QuoteArgv(argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = Quote(a)
	}
	return strings.Join(q, " ")
}

// CommandLine builds the remote command string. Every argv element is quoted.
func CommandLine(r Request) (string, error) {
	if len(r.Argv) == 0 && r.Kind != "pct-enter" {
		return "", errors.New("empty argv")
	}
	switch r.Kind {
	case "pct":
		return fmt.Sprintf("pct exec %d -- %s", r.VMID, QuoteArgv(r.Argv)), nil
	case "qm":
		t := int(r.Timeout.Seconds())
		if t <= 0 {
			t = 300
		}
		return fmt.Sprintf("qm guest exec %d --timeout %d -- %s", r.VMID, t, QuoteArgv(r.Argv)), nil
	case "host":
		return QuoteArgv(r.Argv), nil
	}
	return "", fmt.Errorf("unknown exec kind %q", r.Kind)
}

// ParseQMGuestExec decodes the JSON that `qm guest exec` prints.
func ParseQMGuestExec(b []byte) (out, errOut string, exit int, err error) {
	var v struct {
		Exited   int    `json:"exited"`
		ExitCode int    `json:"exitcode"`
		Out      string `json:"out-data"`
		Err      string `json:"err-data"`
		Signal   int    `json:"signal"`
	}
	if err = json.Unmarshal(bytes.TrimSpace(b), &v); err != nil {
		return "", "", -1, fmt.Errorf("qm guest exec output is not JSON: %w", err)
	}
	if v.Exited == 0 {
		return v.Out, v.Err, -1, errors.New("guest command did not finish (timeout)")
	}
	if v.Signal != 0 {
		return v.Out, v.Err, 128 + v.Signal, nil
	}
	return v.Out, v.Err, v.ExitCode, nil
}

// ---- SSH implementation ----

type SSH struct {
	Addrs   map[string]string // node -> host[:port] (port 22 default)
	User    string
	KeyFile string
	Known   string

	mu      sync.Mutex
	clients map[string]*ssh.Client
	signer  ssh.Signer
	hostCB  ssh.HostKeyCallback
	Dial    func(network, addr string, cfg *ssh.ClientConfig) (*ssh.Client, error) // test hook
}

func NewSSH(addrs map[string]string, keyFile, known string) *SSH {
	return &SSH{Addrs: addrs, User: "root", KeyFile: keyFile, Known: known, clients: map[string]*ssh.Client{}}
}

func (s *SSH) config() (*ssh.ClientConfig, error) {
	if s.signer == nil {
		b, err := os.ReadFile(s.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("ssh key: %w", err)
		}
		sg, err := ssh.ParsePrivateKey(b)
		if err != nil {
			return nil, fmt.Errorf("ssh key: %w", err)
		}
		s.signer = sg
	}
	if s.hostCB == nil {
		cb, err := knownhosts.New(s.Known)
		if err != nil {
			return nil, fmt.Errorf("known_hosts: %w", err)
		}
		s.hostCB = cb
	}
	return &ssh.ClientConfig{User: s.User, Auth: []ssh.AuthMethod{ssh.PublicKeys(s.signer)}, HostKeyCallback: s.hostCB, Timeout: 10 * time.Second}, nil
}

func (s *SSH) client(node string, fresh bool) (*ssh.Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.clients[node]; c != nil && !fresh {
		return c, nil
	}
	if c := s.clients[node]; c != nil {
		c.Close()
		delete(s.clients, node)
	}
	a, ok := s.Addrs[node]
	if !ok {
		return nil, fmt.Errorf("node %q has no address", node)
	}
	if _, _, err := net.SplitHostPort(a); err != nil {
		a = net.JoinHostPort(a, "22")
	}
	cfg, err := s.config()
	if err != nil {
		return nil, err
	}
	d := ssh.Dial
	if s.Dial != nil {
		d = s.Dial
	}
	c, err := d("tcp", a, cfg)
	if err != nil {
		return nil, fmt.Errorf("ssh %s: %w", node, err)
	}
	s.clients[node] = c
	return c, nil
}

func (s *SSH) session(node string) (*ssh.Session, error) {
	c, err := s.client(node, false)
	if err == nil {
		var sess *ssh.Session
		if sess, err = c.NewSession(); err == nil {
			return sess, nil
		}
	}
	c, err2 := s.client(node, true) // stale connection: reconnect once
	if err2 != nil {
		return nil, err2
	}
	return c.NewSession()
}

type lineWriter struct {
	stream string
	out    func(string, []byte)
}

func (w lineWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		cp := make([]byte, len(p))
		copy(cp, p)
		w.out(w.stream, cp)
	}
	return len(p), nil
}

func (s *SSH) Run(ctx context.Context, r Request, out func(string, []byte)) (int, error) {
	line, err := CommandLine(r)
	if err != nil {
		return -1, err
	}
	sess, err := s.session(r.Node)
	if err != nil {
		return -1, err
	}
	defer sess.Close()
	var qmBuf bytes.Buffer
	if r.Kind == "qm" {
		sess.Stdout = &qmBuf
	} else {
		sess.Stdout = lineWriter{"stdout", out}
	}
	sess.Stderr = lineWriter{"stderr", out}
	if err := sess.Start(line); err != nil {
		return -1, err
	}
	done := make(chan error, 1)
	go func() { done <- sess.Wait() }()
	select {
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGTERM)
		_ = sess.Close()
		<-done //nolint:errcheck // wait for the session to end; the result is ctx.Err()
		return -1, ctx.Err()
	case err := <-done:
		code := 0
		var ee *ssh.ExitError
		if errors.As(err, &ee) {
			code, err = ee.ExitStatus(), nil
		}
		if err != nil {
			return -1, err
		}
		if r.Kind == "qm" {
			o, e, c, perr := ParseQMGuestExec(qmBuf.Bytes())
			if o != "" {
				out("stdout", []byte(o))
			}
			if e != "" {
				out("stderr", []byte(e))
			}
			if perr != nil {
				return -1, perr
			}
			return c, nil
		}
		return code, nil
	}
}

type sshPTY struct {
	sess  *ssh.Session
	in    io.WriteCloser
	out   io.Reader
	close sync.Once
}

func (p *sshPTY) Read(b []byte) (int, error)  { return p.out.Read(b) }
func (p *sshPTY) Write(b []byte) (int, error) { return p.in.Write(b) }
func (p *sshPTY) Close() error                { p.close.Do(func() { p.in.Close(); p.sess.Close() }); return nil }
func (p *sshPTY) Resize(cols, rows int) error { return p.sess.WindowChange(rows, cols) }

// OpenPTY starts an interactive session: `pct enter <vmid>` for Kind "pct",
// a login shell on the node for Kind "host".
func (s *SSH) OpenPTY(ctx context.Context, r Request, cols, rows int) (PTY, error) {
	sess, err := s.session(r.Node)
	if err != nil {
		return nil, err
	}
	if cols <= 0 || cols > 500 {
		cols = 80
	}
	if rows <= 0 || rows > 300 {
		rows = 24
	}
	if err := sess.RequestPty("xterm-256color", rows, cols, ssh.TerminalModes{ssh.ECHO: 1, ssh.TTY_OP_ISPEED: 38400, ssh.TTY_OP_OSPEED: 38400}); err != nil {
		sess.Close()
		return nil, err
	}
	in, err := sess.StdinPipe()
	if err != nil {
		sess.Close()
		return nil, err
	}
	stdout, _ := sess.StdoutPipe()
	stderr, _ := sess.StderrPipe()
	merged := io.MultiReader(stdout) // with a PTY, stderr is merged into stdout by the server
	_ = stderr
	switch r.Kind {
	case "pct":
		err = sess.Start(fmt.Sprintf("pct enter %d", r.VMID))
	case "host":
		err = sess.Shell()
	default:
		err = fmt.Errorf("terminal kind %q not supported", r.Kind)
	}
	if err != nil {
		sess.Close()
		return nil, err
	}
	return &sshPTY{sess: sess, in: in, out: merged}, nil
}

func (s *SSH) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for n, c := range s.clients {
		c.Close()
		delete(s.clients, n)
	}
}
