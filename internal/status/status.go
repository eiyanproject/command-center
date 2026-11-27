// Package status reads live guest numbers from VictoriaMetrics (the PVE
// InfluxDB push). Local store first, peer as fallback; both hold a full copy.
package status

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Metrics struct {
	Uptime  float64 `json:"uptime"`
	CPU     float64 `json:"cpu"`      // 0-1
	MemPct  float64 `json:"mem_pct"`  // 0-1
	DiskPct float64 `json:"disk_pct"` // 0-1
}

type Reader struct {
	URLs []string
	HTTP *http.Client
}

func New(urls []string) *Reader {
	return &Reader{URLs: urls, HTTP: &http.Client{Timeout: 8 * time.Second}}
}

var queries = map[string]string{
	"uptime": `last_over_time(system_uptime{object=~"lxc|qemu"}[5m])`,
	"cpu":    `system_cpu{object=~"lxc|qemu"}`,
	"mem":    `system_mem{object=~"lxc|qemu"} / system_maxmem{object=~"lxc|qemu"}`,
	"disk":   `system_disk{object=~"lxc|qemu"} / system_maxdisk{object=~"lxc|qemu"}`,
}

func (r *Reader) query(ctx context.Context, base, q string) (map[int]float64, error) {
	form := url.Values{"query": {q}}
	req, err := http.NewRequestWithContext(ctx, "POST", base+"/api/v1/query", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("%s: %s", base, resp.Status)
	}
	var v struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Value  [2]any            `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(b, &v); err != nil || v.Status != "success" {
		return nil, fmt.Errorf("%s: bad PromQL response", base)
	}
	out := map[int]float64{}
	for _, s := range v.Data.Result {
		id, err := strconv.Atoi(s.Metric["vmid"])
		str, _ := s.Value[1].(string)
		f, err2 := strconv.ParseFloat(str, 64)
		if err != nil || err2 != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			continue
		}
		out[id] = f
	}
	return out, nil
}

// Guests returns metrics by vmid from the first store that answers every query.
func (r *Reader) Guests(ctx context.Context) (map[int]Metrics, string, error) {
	var last error
	for _, base := range r.URLs {
		res := map[string]map[int]float64{}
		ok := true
		for name, q := range queries {
			m, err := r.query(ctx, base, q)
			if err != nil {
				last, ok = err, false
				break
			}
			res[name] = m
		}
		if !ok {
			continue
		}
		out := map[int]Metrics{}
		for id, up := range res["uptime"] {
			out[id] = Metrics{Uptime: up, CPU: res["cpu"][id], MemPct: res["mem"][id], DiskPct: res["disk"][id]}
		}
		return out, base, nil
	}
	if last == nil {
		last = errors.New("no metrics stores configured")
	}
	return nil, "", last
}

// Ping reports whether any store answers (used by /readyz).
func (r *Reader) Ping(ctx context.Context) error {
	var last error = errors.New("no metrics stores configured")
	for _, base := range r.URLs {
		if _, err := r.query(ctx, base, "vector(1)"); err == nil {
			return nil
		} else {
			last = err
		}
	}
	return last
}
