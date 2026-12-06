// Command cc is the Homelab Command Center: one static binary per Proxmox node.
//
//	cc [serve]            run the server (config from CC_* env)
//	cc adduser <name>     create the single user; reads the password from stdin, prints the TOTP setup key and URI
//	cc demo               run against an in-memory fake cluster on 127.0.0.1:8090 (no Proxmox, no SSH)
//	cc totp <secret>      print the current code for a base32 secret (demo/testing)
//	cc version
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"command-center/internal/actions"
	"command-center/internal/auth"
	"command-center/internal/config"
	"command-center/internal/jobs"
	"command-center/internal/metrics"
	"command-center/internal/pve"
	"command-center/internal/remote"
	"command-center/internal/secret"
	"command-center/internal/server"
	"command-center/internal/status"
	"command-center/internal/store"
)

var version = "dev"

func main() {
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve(false)
	case "demo":
		err = serve(true)
	case "adduser":
		if len(os.Args) < 3 {
			err = errors.New("usage: cc adduser <name>   (password on stdin)")
		} else {
			err = adduser(os.Args[2])
		}
	case "totp":
		if len(os.Args) < 3 {
			err = errors.New("usage: cc totp <secret>")
		} else {
			fmt.Println(auth.CodeAt(os.Args[2], time.Now()))
		}
	case "version":
		fmt.Println(version)
	default:
		err = fmt.Errorf("unknown command %q", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "cc:", err)
		os.Exit(1)
	}
}

func logger(node string) *slog.Logger {
	h := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			switch a.Key { // match the service contract's field names
			case slog.TimeKey:
				a.Key = "ts"
			case slog.MessageKey:
				a.Key = "msg"
			case slog.LevelKey:
				a.Key = "level"
				a.Value = slog.StringValue(strings.ToLower(a.Value.String()))
			}
			return a
		}})
	return slog.New(h).With("svc", "cc", "node", node)
}

func adduser(name string) error {
	c, err := config.Load(version)
	if err != nil {
		return err
	}
	fmt.Fprint(os.Stderr, "password (min 12 chars, read from stdin): ")
	pw, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	pw = strings.TrimRight(pw, "\r\n")
	hash, err := auth.HashPassword(pw)
	if err != nil {
		return err
	}
	box, err := secret.LoadOrCreate(c.SecretKeyFile)
	if err != nil {
		return err
	}
	st, err := store.Open(c.DB)
	if err != nil {
		return err
	}
	defer st.Close()
	sec, uri, err := auth.NewTOTPSecret("CommandCenter", name)
	if err != nil {
		return err
	}
	enc, err := box.Seal(sec)
	if err != nil {
		return err
	}
	if err := st.CreateUser(name, hash, enc); err != nil {
		return err
	}
	writeTOTPSetup(os.Stdout, name, sec, uri)
	return nil
}

// writeTOTPSetup tells the user how to add the TOTP secret. There is no QR
// code: the key is typed (or pasted) into the app as a setup key.
func writeTOTPSetup(w io.Writer, name, sec, uri string) {
	fmt.Fprintf(w, "user %s created. Two-factor setup, shown once:\n\n", name)
	fmt.Fprint(w, "In your authenticator app (Aegis, 2FAS, Google Authenticator, iOS Passwords...)\n")
	fmt.Fprint(w, "choose \"Enter a setup key\" and paste this key (time-based, 6 digits):\n\n")
	fmt.Fprintf(w, "  %s\n\n", sec)
	fmt.Fprint(w, "Apps that take a link instead can use:\n\n")
	fmt.Fprintf(w, "  %s\n\n", uri)
	fmt.Fprint(w, "Then run `clear` so the key does not stay on screen.\n")
}

func serve(demo bool) error {
	cfg, err := config.Load(version)
	if err != nil {
		return err
	}
	log := logger(cfg.NodeName)
	var (
		api  pve.API
		exec remote.Executor
	)
	if demo {
		dir, _ := os.MkdirTemp("", "cc-demo-")
		cfg.DB, cfg.SecretKeyFile = filepath.Join(dir, "cc.db"), filepath.Join(dir, "secret.key")
		cfg.ActionsFile, cfg.Listen, cfg.NodeName = "", "127.0.0.1:8090", "cc-demo"
		cfg.MetricsURLs = nil
		api, exec = pve.NewDemo(), &remote.Fake{Delay: 400 * time.Millisecond}
	} else {
		if err := cfg.Validate(); err != nil {
			return err
		}
		c, err := pve.New(pve.Config{Nodes: cfg.PVENodes, Order: orderFirst(cfg), TokenID: cfg.PVETokenID, TokenSec: cfg.PVETokenSec,
			CAFile: cfg.PVECAFile, Insecure: cfg.PVEInsecure, OSMap: cfg.OSOverrides})
		if err != nil {
			return err
		}
		api = c
		hosts := map[string]string{}
		for n, a := range cfg.PVENodes {
			hosts[n] = hostOnly(a)
		}
		exec = remote.NewSSH(hosts, cfg.SSHKey, cfg.SSHKnownHosts)
	}
	st, err := store.Open(cfg.DB)
	if err != nil {
		return err
	}
	defer st.Close()
	if n, err := st.FailInterrupted(); err == nil && n > 0 {
		log.Warn("marked interrupted jobs as failed", "count", n)
	}
	box, err := secret.LoadOrCreate(cfg.SecretKeyFile)
	if err != nil {
		return err
	}
	var lib *actions.Library
	if demo {
		lib, err = actions.Parse([]byte(demoActions))
		if err == nil {
			err = seedDemoUser(st, box)
		}
	} else {
		lib, err = actions.Load(cfg.ActionsFile)
	}
	if err != nil {
		return err
	}
	m := metrics.New()
	cache := pve.NewCache(api)
	mgr := jobs.New(st, exec, api, m, log)
	srv := server.New(server.Deps{Cfg: cfg, Store: st, Box: box, Lib: lib, PVE: cache, Status: status.New(cfg.MetricsURLs),
		Jobs: mgr, Exec: exec, M: m, Log: log})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	mgr.SetBase(ctx)
	go srv.RunInventory(ctx)
	if !demo {
		srv.RunScheduled(ctx, filepath.Join(filepath.Dir(cfg.DB), "backup"), 90)
		_ = os.MkdirAll(filepath.Join(filepath.Dir(cfg.DB), "backup"), 0o750)
	}

	hs := &http.Server{Addr: cfg.Listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	errc := make(chan error, 1)
	go func() { errc <- hs.ListenAndServe() }()
	log.Info("listening", "addr", cfg.Listen, "version", version, "demo", demo)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	sc, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = hs.Shutdown(sc)
	mgr.Wait()
	return nil
}

func orderFirst(c *config.Config) []string {
	if c.LocalPVE == "" {
		return c.PVENodeOrder
	}
	out := []string{c.LocalPVE}
	for _, n := range c.PVENodeOrder {
		if n != c.LocalPVE {
			out = append(out, n)
		}
	}
	return out
}

func hostOnly(a string) string {
	a = strings.TrimPrefix(strings.TrimPrefix(a, "https://"), "http://")
	if i := strings.LastIndex(a, ":"); i > 0 && !strings.Contains(a[i:], "]") {
		return a[:i]
	}
	return a
}

func seedDemoUser(st *store.Store, box *secret.Box) error {
	hash, err := auth.HashPassword("demo-password-123")
	if err != nil {
		return err
	}
	sec := "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"
	enc, err := box.Seal(sec)
	if err != nil {
		return err
	}
	fmt.Println("DEMO login: user=demo password=demo-password-123  TOTP secret=" + sec + "  (cc totp " + sec + ")")
	return st.CreateUser("demo", hash, enc)
}
