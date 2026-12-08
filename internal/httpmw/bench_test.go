package httpmw_test

import (
	"io"
	"net/http"
	"slices"
	"sync"
	"testing"

	"saring/internal/httpmw"
	"saring/internal/model"
	"saring/internal/policy"
	"saring/internal/replay"
	"saring/internal/sim"
)

var (
	benchOnce sync.Once
	benchRecs []replay.Record
)

/*
benchTrace mengambil 50.000 request war 11 mulai T=-5 s: jendela tersibuk,
berisi lonjakan Hold sesudah buka, jadi Check model benar-benar menilai
vektor, bukan cuma lewat. Session-nya punya riwayat karena request sebelum
jendela ikut diputar ke Tracker lewat warm-up di setiap sub-benchmark.
*/
func benchTrace(b *testing.B) []replay.Record {
	benchOnce.Do(func() {
		recs, _, _ := replay.Capture(sim.New(sim.DefaultConfig(11)), sim.Allow{})
		i := 0
		for i < len(recs) && recs[i].T < -5000 {
			i++
		}
		lo := max(i-50_000, 0)
		benchRecs = slices.Clone(recs[lo : i+50_000])
	})
	return benchRecs
}

/*
BenchmarkMiddleware mengukur biaya middleware per request di atas handler
yang hampir kosong, dengan campuran route asli dari trace (sekitar 40%
asset, 38% beacon, 19% event, sisanya page, Hold, dan checkout). "bare"
adalah handler tanpa middleware sebagai pembanding. Jam middleware
mengikuti T trace, digeser maju setiap putaran supaya waktu tidak mundur.
*/
func BenchmarkMiddleware(b *testing.B) {
	all := benchTrace(b)
	warm, recs := all[:50_000], all[50_000:]
	reqs := make([]*http.Request, len(recs))
	bodies := make([]*rewindBody, len(recs))
	for i := range recs {
		reqs[i], bodies[i] = rawRequest(b, &recs[i])
	}
	span := recs[len(recs)-1].T - recs[0].T + 1000

	m, err := model.Load("../../model/model.json")
	if err != nil {
		b.Fatal(err)
	}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	})
	pols := []struct {
		name string
		make func() sim.Policy
	}{
		{"bare", nil},
		{"none", func() sim.Policy { return sim.Allow{} }},
		{"rules", func() sim.Policy { return policy.NewRules() }},
		{"model", func() sim.Policy { return policy.NewModel(m, m.Threshold()) }},
	}
	for _, pc := range pols {
		b.Run(pc.name, func(b *testing.B) {
			var T int64
			var h http.Handler = next
			var mw *httpmw.Middleware
			if pc.make != nil {
				p := pc.make()
				var c sim.Client
				for i := range warm {
					req := warm[i].Request(&c)
					p.Check(&req)
					p.Observe(&req, sim.OK)
				}
				mw = httpmw.New(next, p, httpmw.Options{Now: func() int64 { return T }, TrustedProxies: loopback})
				h = mw
			}
			w := &nopWriter{h: http.Header{}}
			var epoch int64
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				k := i % len(recs)
				if k == 0 && i > 0 {
					epoch += span
				}
				T = recs[k].T + epoch
				body := bodies[k]
				body.off = 0
				reqs[k].Body = body
				clear(w.h)
				h.ServeHTTP(w, reqs[k])
			}
			if mw != nil {
				s := mw.Stats()
				b.ReportMetric(float64(s.Decision.Quantile(0.5)), "hold-p50-ns")
				b.ReportMetric(float64(s.Decision.Quantile(0.99)), "hold-p99-ns")
			}
		})
	}
}
