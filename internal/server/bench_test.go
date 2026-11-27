package server

import "testing"

// make bench: records inventory and healthz latency.
func BenchmarkInventory(b *testing.B) {
	t := &testing.T{}
	e := newEnv(t)
	e.login()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if c, _, _ := e.do("GET", "/api/v1/inventory", nil); c != 200 {
			b.Fatal(c)
		}
	}
}

func BenchmarkHealthz(b *testing.B) {
	t := &testing.T{}
	e := newEnv(t)
	for i := 0; i < b.N; i++ {
		e.do("GET", "/healthz", nil)
	}
}
