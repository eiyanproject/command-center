// Package pve talks to the Proxmox API (inventory, power, quorum) with an API
// token, and keeps a cached inventory (vmid -> owning node).
package pve

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

type Guest struct {
	VMID     int      `json:"vmid"`
	Name     string   `json:"name"`
	Kind     string   `json:"kind"` // lxc | vm
	Node     string   `json:"node"`
	Status   string   `json:"status"` // running | stopped | unknown
	CPU      float64  `json:"cpu"`
	Mem      int64    `json:"mem"`
	MaxMem   int64    `json:"maxmem"`
	Disk     int64    `json:"disk"`
	MaxDisk  int64    `json:"maxdisk"`
	Uptime   int64    `json:"uptime"`
	Tags     []string `json:"tags"`
	OSFamily string   `json:"os_family"`
	Updates  *int     `json:"updates,omitempty"`
}

type Node struct {
	Name   string `json:"name"`
	Status string `json:"status"` // online | offline | unknown
	Addr   string `json:"-"`
}

type Snapshot struct {
	Guests  []Guest   `json:"guests"`
	Nodes   []Node    `json:"nodes"`
	Quorate bool      `json:"quorate"`
	Fetched time.Time `json:"fetched"`
	Via     string    `json:"via"`
}

// API is what the rest of the app needs; tests substitute a fake.
type API interface {
	Snapshot(ctx context.Context) (*Snapshot, error)
	Power(ctx context.Context, g Guest, op string, log func(string)) error
}

type Config struct {
	Nodes     map[string]string
	Order     []string // preferred first
	TokenID   string
	TokenSec  string
	CAFile    string
	Insecure  bool
	OSMap     map[int]string
	HTTP      *http.Client
	PollEvery time.Duration
}

type Client struct {
	c    Config
	http *http.Client

	osMu    sync.Mutex
	osCache map[int]osEntry // vmid -> ostype read from the LXC's config
}

// osEntry remembers the OS read for a guest; a new name for the same vmid
// (a re-created container) reads it again.
type osEntry struct{ name, os string }

func New(c Config) (*Client, error) {
	h := c.HTTP
	if h == nil {
		// Accepted (Semgrep): verification is skipped only when the owner sets
		// CC_PVE_INSECURE=1, for Proxmox's self-signed certificate on the LAN.
		// CC_PVE_CA_FILE is the safe way.
		// nosemgrep: problem-based-packs.insecure-transport.go-stdlib.bypass-tls-verification.bypass-tls-verification
		tc := &tls.Config{MinVersion: tls.VersionTLS12}
		if c.Insecure {
			tc.InsecureSkipVerify = true
		} else if c.CAFile != "" {
			pem, err := os.ReadFile(c.CAFile)
			if err != nil {
				return nil, err
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, errors.New("CC_PVE_CA_FILE has no certificates")
			}
			tc.RootCAs = pool
		}
		h = &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{TLSClientConfig: tc}}
	}
	if c.PollEvery == 0 {
		c.PollEvery = time.Second
	}
	return &Client{c: c, http: h, osCache: map[int]osEntry{}}, nil
}

func addr(a string) string {
	if strings.HasPrefix(a, "http://") || strings.HasPrefix(a, "https://") {
		return strings.TrimRight(a, "/")
	}
	if _, _, err := net.SplitHostPort(a); err != nil {
		a = net.JoinHostPort(a, "8006")
	}
	return "https://" + a
}

func (c *Client) do(ctx context.Context, base, method, path string, form url.Values, out any) error {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, addr(base)+"/api2/json"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "PVEAPIToken="+c.c.TokenID+"="+c.c.TokenSec)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode/100 != 2 {
		// never echo the token; PVE's message (e.g. "cluster not ready - no quorum?") is what the user needs
		return fmt.Errorf("pve %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(b)))
	}
	if out != nil {
		var env struct {
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(b, &env); err != nil {
			return err
		}
		return json.Unmarshal(env.Data, out)
	}
	return nil
}

func (c *Client) order() []string {
	seen := map[string]bool{}
	out := []string{}
	for _, n := range c.c.Order {
		if _, ok := c.c.Nodes[n]; ok && !seen[n] {
			out = append(out, n)
			seen[n] = true
		}
	}
	rest := []string{}
	for n := range c.c.Nodes {
		if !seen[n] {
			rest = append(rest, n)
		}
	}
	sort.Strings(rest)
	return append(out, rest...)
}

type rawRes struct {
	Type    string  `json:"type"`
	Node    string  `json:"node"`
	VMID    int     `json:"vmid"`
	Name    string  `json:"name"`
	Status  string  `json:"status"`
	CPU     float64 `json:"cpu"`
	Mem     int64   `json:"mem"`
	MaxMem  int64   `json:"maxmem"`
	Disk    int64   `json:"disk"`
	MaxDisk int64   `json:"maxdisk"`
	Uptime  int64   `json:"uptime"`
	Tags    string  `json:"tags"`
}

// Snapshot asks the nodes in preference order; the first that answers wins.
func (c *Client) Snapshot(ctx context.Context) (*Snapshot, error) {
	var lastErr error
	for _, n := range c.order() {
		var res []rawRes
		if err := c.do(ctx, c.c.Nodes[n], "GET", "/cluster/resources", nil, &res); err != nil {
			lastErr = err
			continue
		}
		s := &Snapshot{Fetched: time.Now(), Via: n, Quorate: true}
		down := map[string]bool{}
		known := map[string]bool{}
		for _, r := range res {
			if r.Type == "node" {
				st := "online"
				if r.Status != "online" {
					st = "offline"
					down[r.Node] = true
				}
				known[r.Node] = true
				s.Nodes = append(s.Nodes, Node{Name: r.Node, Status: st, Addr: c.c.Nodes[r.Node]})
			}
		}
		// configured nodes missing from the answer are unknown
		for name, a := range c.c.Nodes {
			if !known[name] {
				s.Nodes = append(s.Nodes, Node{Name: name, Status: "unknown", Addr: a})
				down[name] = true
			}
		}
		var cs []struct {
			Type    string `json:"type"`
			Quorate int    `json:"quorate"`
		}
		if err := c.do(ctx, c.c.Nodes[n], "GET", "/cluster/status", nil, &cs); err == nil {
			for _, x := range cs {
				if x.Type == "cluster" {
					s.Quorate = x.Quorate == 1
				}
			}
		}
		for _, r := range res {
			if r.Type != "lxc" && r.Type != "qemu" {
				continue
			}
			g := Guest{VMID: r.VMID, Name: r.Name, Node: r.Node, Status: r.Status, CPU: r.CPU, Mem: r.Mem, MaxMem: r.MaxMem,
				Disk: r.Disk, MaxDisk: r.MaxDisk, Uptime: r.Uptime, Kind: "lxc"}
			if r.Type == "qemu" {
				g.Kind = "vm"
			}
			if r.Tags != "" {
				g.Tags = strings.FieldsFunc(r.Tags, func(c rune) bool { return c == ';' || c == ',' })
			}
			if down[r.Node] {
				g.Status = "unknown"
			}
			g.OSFamily = osFamily(g, c.c.OSMap)
			if g.OSFamily == "" {
				g.OSFamily = c.lxcOS(ctx, n, g, down[g.Node])
			}
			s.Guests = append(s.Guests, g)
		}
		sort.Slice(s.Guests, func(i, j int) bool { return s.Guests[i].VMID < s.Guests[j].VMID })
		sort.Slice(s.Nodes, func(i, j int) bool { return s.Nodes[i].Name < s.Nodes[j].Name })
		return s, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no PVE nodes configured")
	}
	return nil, lastErr
}

// osFamily applies the owner's choices first: CC_OS_MAP, then a tag
// (alpine, debian, ubuntu, or the same with "os-"). VMs without either are
// assumed Debian-based. An LXC without either returns "" and its ostype is
// read from Proxmox.
func osFamily(g Guest, m map[int]string) string {
	if v, ok := m[g.VMID]; ok {
		return v
	}
	for _, t := range g.Tags {
		t = strings.ToLower(t)
		for _, f := range []string{"alpine", "debian", "ubuntu"} {
			if t == f || t == "os-"+f {
				return f
			}
		}
	}
	if g.Kind == "vm" {
		return "debian" // override with CC_OS_MAP
	}
	return ""
}

// familyOf maps a Proxmox LXC ostype to the family actions match on. Ubuntu
// and Devuan are Debian family (apt); anything else keeps its own name, so it
// never matches an apt or apk action by mistake.
func familyOf(ostype string) string {
	switch ostype = strings.ToLower(strings.TrimSpace(ostype)); ostype {
	case "ubuntu", "devuan":
		return "debian"
	case "":
		return "unknown"
	}
	return ostype
}

// lxcOS reads the guest's ostype from its config once and caches it. When the
// read fails, or the owning node is down and nothing is cached, it answers
// "unknown" (never a guess) and tries again on the next snapshot.
func (c *Client) lxcOS(ctx context.Context, via string, g Guest, nodeDown bool) string {
	c.osMu.Lock()
	e, ok := c.osCache[g.VMID]
	c.osMu.Unlock()
	if ok && e.name == g.Name {
		return e.os
	}
	if nodeDown {
		return "unknown"
	}
	var cfg struct {
		OSType string `json:"ostype"`
	}
	path := fmt.Sprintf("/nodes/%s/lxc/%d/config", url.PathEscape(g.Node), g.VMID)
	if err := c.do(ctx, c.c.Nodes[via], "GET", path, nil, &cfg); err != nil {
		return "unknown"
	}
	fam := familyOf(cfg.OSType)
	c.osMu.Lock()
	c.osCache[g.VMID] = osEntry{name: g.Name, os: fam}
	c.osMu.Unlock()
	return fam
}

// Power runs start|shutdown|reboot|stop on the API of the node that owns the guest,
// then waits for the task and reports its exit status.
func (c *Client) Power(ctx context.Context, g Guest, op string, log func(string)) error {
	switch op {
	case "start", "shutdown", "reboot", "stop":
	default:
		return fmt.Errorf("power op %q not allowed", op)
	}
	kind := "lxc"
	if g.Kind == "vm" {
		kind = "qemu"
	}
	base, ok := c.c.Nodes[g.Node]
	if !ok {
		return fmt.Errorf("node %q is not configured", g.Node)
	}
	var upid string
	path := fmt.Sprintf("/nodes/%s/%s/%d/status/%s", url.PathEscape(g.Node), kind, g.VMID, op)
	if err := c.do(ctx, base, "POST", path, url.Values{}, &upid); err != nil {
		return err
	}
	log("task " + upid)
	tp := fmt.Sprintf("/nodes/%s/tasks/%s/status", url.PathEscape(g.Node), url.PathEscape(upid))
	for {
		var st struct {
			Status     string `json:"status"`
			ExitStatus string `json:"exitstatus"`
		}
		if err := c.do(ctx, base, "GET", tp, nil, &st); err != nil {
			return err
		}
		if st.Status == "stopped" {
			if st.ExitStatus != "OK" {
				return fmt.Errorf("task finished with %q", st.ExitStatus)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.c.PollEvery):
		}
	}
}

// ---- cache ----

type Cache struct {
	api    API
	mu     sync.RWMutex
	snap   *Snapshot
	err    error
	last   time.Time // last good fetch
	OnTick func(ok bool, s *Snapshot)
}

func NewCache(api API) *Cache { return &Cache{api: api} }

// Refresh fetches once and stores the result (or the error, keeping the old snapshot).
func (c *Cache) Refresh(ctx context.Context) error {
	s, err := c.api.Snapshot(ctx)
	c.mu.Lock()
	if err == nil {
		c.snap, c.err, c.last = s, nil, time.Now()
	} else {
		c.err = err
	}
	cb := c.OnTick
	c.mu.Unlock()
	if cb != nil {
		cb(err == nil, s)
	}
	return err
}

func (c *Cache) Run(ctx context.Context, every time.Duration) {
	_ = c.Refresh(ctx)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_ = c.Refresh(ctx)
		}
	}
}

func (c *Cache) Get() (*Snapshot, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.snap, c.err
}

// Age is seconds since the last good fetch (huge when there was none).
func (c *Cache) Age() float64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.last.IsZero() {
		return 1e9
	}
	return time.Since(c.last).Seconds()
}

func (c *Cache) Guest(vmid int) (Guest, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.snap == nil {
		return Guest{}, false
	}
	for _, g := range c.snap.Guests {
		if g.VMID == vmid {
			return g, true
		}
	}
	return Guest{}, false
}

// Merge overlays live status numbers (from VictoriaMetrics) on cached guests.
func (c *Cache) NodeByName(name string) (Node, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.snap == nil {
		return Node{}, false
	}
	for _, n := range c.snap.Nodes {
		if n.Name == name {
			return n, true
		}
	}
	return Node{}, false
}
