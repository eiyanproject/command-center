// Package metrics is a tiny Prometheus text-format registry (no dependencies).
package metrics

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"sync"
)

type Registry struct {
	mu       sync.Mutex
	counters map[string]map[string]float64 // name -> labels -> value
	gauges   map[string]map[string]float64
	hists    map[string]map[string]*hist
	help     map[string]string
	buckets  []float64
}

type hist struct {
	counts []uint64
	sum    float64
	n      uint64
}

func New() *Registry {
	return &Registry{
		counters: map[string]map[string]float64{},
		gauges:   map[string]map[string]float64{},
		hists:    map[string]map[string]*hist{},
		help:     map[string]string{},
		buckets:  []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 300, 900},
	}
}

func (r *Registry) Help(name, h string) { r.mu.Lock(); r.help[name] = h; r.mu.Unlock() }

func lbl(kv []string) string {
	if len(kv) == 0 {
		return ""
	}
	parts := make([]string, 0, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		v := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(kv[i+1])
		parts = append(parts, fmt.Sprintf(`%s="%s"`, kv[i], v))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func (r *Registry) Inc(name string, kv ...string) { r.Add(name, 1, kv...) }

func (r *Registry) Add(name string, v float64, kv ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.counters[name] == nil {
		r.counters[name] = map[string]float64{}
	}
	r.counters[name][lbl(kv)] += v
}

func (r *Registry) Set(name string, v float64, kv ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gauges[name] == nil {
		r.gauges[name] = map[string]float64{}
	}
	r.gauges[name][lbl(kv)] = v
}

func (r *Registry) Observe(name string, v float64, kv ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hists[name] == nil {
		r.hists[name] = map[string]*hist{}
	}
	l := lbl(kv)
	h := r.hists[name][l]
	if h == nil {
		h = &hist{counts: make([]uint64, len(r.buckets))}
		r.hists[name][l] = h
	}
	for i, b := range r.buckets {
		if v <= b {
			h.counts[i]++
		}
	}
	h.sum += v
	h.n++
}

func keys[V any](m map[string]V) []string {
	k := make([]string, 0, len(m))
	for s := range m {
		k = append(k, s)
	}
	sort.Strings(k)
	return k
}

func (r *Registry) head(w io.Writer, name, typ string) {
	if h := r.help[name]; h != "" {
		fmt.Fprintf(w, "# HELP %s %s\n", name, h)
	}
	fmt.Fprintf(w, "# TYPE %s %s\n", name, typ)
}

// Render writes the exposition format.
func (r *Registry) Render(w io.Writer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, n := range keys(r.counters) {
		r.head(w, n, "counter")
		for _, l := range keys(r.counters[n]) {
			fmt.Fprintf(w, "%s%s %g\n", n, l, r.counters[n][l])
		}
	}
	for _, n := range keys(r.gauges) {
		r.head(w, n, "gauge")
		for _, l := range keys(r.gauges[n]) {
			fmt.Fprintf(w, "%s%s %g\n", n, l, r.gauges[n][l])
		}
	}
	for _, n := range keys(r.hists) {
		r.head(w, n, "histogram")
		for _, l := range keys(r.hists[n]) {
			h := r.hists[n][l]
			inner := strings.Trim(l, "{}")
			sep := ""
			if inner != "" {
				sep = ","
			}
			for i, b := range r.buckets {
				fmt.Fprintf(w, "%s_bucket{%s%sle=\"%g\"} %d\n", n, inner, sep, b, h.counts[i])
			}
			fmt.Fprintf(w, "%s_bucket{%s%sle=\"+Inf\"} %d\n", n, inner, sep, h.n)
			fmt.Fprintf(w, "%s_sum%s %g\n%s_count%s %d\n", n, l, math.Round(h.sum*1e6)/1e6, n, l, h.n)
		}
	}
}
