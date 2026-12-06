package pve

import (
	"context"
	"sync"
	"time"
)

// Demo is an in-memory cluster for `cc demo`: no Proxmox, no SSH, no network.
type Demo struct {
	mu     sync.Mutex
	guests []Guest
}

func NewDemo() *Demo {
	mk := func(id int, name, kind, node, st string, tags ...string) Guest {
		g := Guest{VMID: id, Name: name, Kind: kind, Node: node, Status: st, Tags: tags, OSFamily: "debian",
			MaxMem: 512 << 20, MaxDisk: 8 << 30, Mem: int64(id%7+1) * 40 << 20, Disk: int64(id%5+1) << 30, CPU: float64(id%9) / 100, Uptime: 86400 * int64(id%20+1)}
		if st != "running" {
			g.Uptime, g.Mem, g.CPU = 0, 0, 0
		}
		return g
	}
	g := []Guest{
		mk(100, "media", "lxc", "pve1", "running"), mk(103, "remote-desktop", "lxc", "pve1", "running"),
		mk(105, "dashboard", "lxc", "pve1", "running", "router"), mk(106, "dns", "lxc", "pve1", "running"),
		mk(109, "chat", "lxc", "pve1", "stopped"), mk(111, "media-old", "lxc", "pve1", "stopped"),
		mk(114, "editor", "lxc", "pve1", "running"), mk(201, "mon-pve1", "lxc", "pve1", "running"),
		mk(101, "nas", "vm", "pve2", "running"), mk(102, "photos", "lxc", "pve2", "stopped"),
		mk(104, "netmap", "lxc", "pve2", "running"), mk(107, "sync", "lxc", "pve2", "running"),
		mk(108, "tracker", "lxc", "pve2", "running"), mk(110, "notes", "lxc", "pve2", "running"),
		mk(112, "budget", "lxc", "pve2", "running"), mk(113, "library", "lxc", "pve2", "running"),
		mk(115, "recipes", "lxc", "pve2", "running"), mk(116, "lessons", "lxc", "pve2", "running"),
		mk(200, "mon-pve2", "lxc", "pve2", "running"),
	}
	for i := range g {
		if g[i].VMID == 113 { // one Alpine guest, so Alpine actions have a target
			g[i].OSFamily = "alpine"
		}
	}
	return &Demo{guests: g}
}

func (d *Demo) Snapshot(context.Context) (*Snapshot, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	gs := append([]Guest(nil), d.guests...)
	return &Snapshot{Guests: gs, Quorate: true, Fetched: time.Now(), Via: "demo",
		Nodes: []Node{{Name: "pve1", Status: "online"}, {Name: "pve2", Status: "online"}}}, nil
}

func (d *Demo) Power(ctx context.Context, g Guest, op string, log func(string)) error {
	log("demo task UPID:demo:" + op)
	select {
	case <-time.After(600 * time.Millisecond):
	case <-ctx.Done():
		return ctx.Err()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.guests {
		if d.guests[i].VMID == g.VMID {
			switch op {
			case "start", "reboot":
				d.guests[i].Status = "running"
			case "shutdown", "stop":
				d.guests[i].Status = "stopped"
			}
		}
	}
	return nil
}
