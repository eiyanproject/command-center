// Package config reads the CC_* environment (see deploy/env.example).
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

type Config struct {
	Listen        string
	NodeName      string
	LocalPVE      string
	PVENodes      map[string]string // node name -> address (host or host:port)
	PVENodeOrder  []string
	PVETokenID    string
	PVETokenSec   string
	PVECAFile     string
	PVEInsecure   bool
	SSHKey        string
	SSHKnownHosts string
	MetricsURLs   []string
	DB            string
	ActionsFile   string
	SecretKeyFile string
	SessionTTLMin int
	AbsTTLMin     int
	KillSwitch    bool
	MonitorToken  string // read-only bearer token for /api/v1/monitor/*; empty disables the endpoint
	OSOverrides   map[int]string
	Version       string
}

func get(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

// Load parses the environment. Required values are checked by Validate.
func Load(version string) (*Config, error) {
	c := &Config{
		Listen:        get("CC_LISTEN", "127.0.0.1:8090"),
		NodeName:      get("CC_NODE_NAME", "cc"),
		LocalPVE:      get("CC_LOCAL_PVE", ""),
		PVETokenID:    get("CC_PVE_TOKEN_ID", ""),
		PVETokenSec:   get("CC_PVE_TOKEN_SECRET", ""),
		PVECAFile:     get("CC_PVE_CA_FILE", ""),
		PVEInsecure:   get("CC_PVE_INSECURE", "") == "1",
		SSHKey:        get("CC_SSH_KEY", "/etc/cc/id_ed25519"),
		SSHKnownHosts: get("CC_SSH_KNOWN_HOSTS", "/etc/cc/known_hosts"),
		DB:            get("CC_DB", "/var/lib/cc/cc.db"),
		ActionsFile:   get("CC_ACTIONS", "/etc/cc/actions.yaml"),
		SecretKeyFile: get("CC_SECRET_KEY_FILE", "/etc/cc/secret.key"),
		KillSwitch:    get("CC_KILL_SWITCH", "") == "1",
		MonitorToken:  get("CC_MONITOR_TOKEN", ""),
		PVENodes:      map[string]string{},
		OSOverrides:   map[int]string{},
		Version:       version,
	}
	if f := get("CC_MONITOR_TOKEN_FILE", ""); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("CC_MONITOR_TOKEN_FILE: %w", err)
		}
		c.MonitorToken = strings.TrimSpace(string(b))
	}
	if c.MonitorToken != "" && len(c.MonitorToken) < 24 {
		return nil, fmt.Errorf("monitor token must be at least 24 characters")
	}
	var err error
	if c.SessionTTLMin, err = strconv.Atoi(get("CC_SESSION_TTL_MIN", "60")); err != nil {
		return nil, fmt.Errorf("CC_SESSION_TTL_MIN: %w", err)
	}
	if c.AbsTTLMin, err = strconv.Atoi(get("CC_SESSION_ABS_TTL_MIN", "720")); err != nil {
		return nil, fmt.Errorf("CC_SESSION_ABS_TTL_MIN: %w", err)
	}
	for _, kv := range strings.Split(get("CC_PVE_NODES", ""), ",") {
		kv = strings.TrimSpace(kv)
		if kv == "" {
			continue
		}
		n, a, ok := strings.Cut(kv, "=")
		if !ok || n == "" || a == "" {
			return nil, fmt.Errorf("CC_PVE_NODES: bad entry %q (want name=address)", kv)
		}
		c.PVENodes[n] = a
		c.PVENodeOrder = append(c.PVENodeOrder, n)
	}
	for _, u := range strings.Split(get("CC_METRICS_URLS", ""), ",") {
		if u = strings.TrimRight(strings.TrimSpace(u), "/"); u != "" {
			c.MetricsURLs = append(c.MetricsURLs, u)
		}
	}
	for _, kv := range strings.Split(get("CC_OS_MAP", ""), ",") {
		kv = strings.TrimSpace(kv)
		if kv == "" {
			continue
		}
		id, os_, ok := strings.Cut(kv, "=")
		n, e := strconv.Atoi(id)
		if !ok || e != nil {
			return nil, fmt.Errorf("CC_OS_MAP: bad entry %q (want vmid=os)", kv)
		}
		c.OSOverrides[n] = os_
	}
	return c, nil
}

// Validate returns the first missing required setting for a server run.
func (c *Config) Validate() error {
	if len(c.PVENodes) == 0 {
		return fmt.Errorf("CC_PVE_NODES is required (name=address,...)")
	}
	if c.PVETokenID == "" || c.PVETokenSec == "" {
		return fmt.Errorf("CC_PVE_TOKEN_ID and CC_PVE_TOKEN_SECRET are required")
	}
	if c.LocalPVE != "" {
		if _, ok := c.PVENodes[c.LocalPVE]; !ok {
			return fmt.Errorf("CC_LOCAL_PVE %q is not in CC_PVE_NODES", c.LocalPVE)
		}
	}
	return nil
}
