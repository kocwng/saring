/*
site menjalankan situs tiket mainan di belakang middleware Saring.

	go run ./cmd/site -policy model -addr 127.0.0.1:8080 -open 30s

Policy:

	off           tanpa middleware sama sekali (baseline throughput)
	none          middleware dengan sim.Allow: pemetaan request tetap jalan, tidak pernah challenge
	rules         baseline rule lebar (sama dengan rules_broad di cmd/war)
	rules_strong  hanya rule yang hampir tidak pernah menyala untuk browser manusia
	model         model HGB dari -model
	hybrid        rules_strong OR model

GET /debug/saring mengembalikan T saat ini, counter middleware, dan state
site dalam JSON. Endpoint ini di luar middleware, jadi tidak ikut dihitung.

Untuk replay trace yang dipadatkan (cmd/loadgen), jam bisa diganti dengan
-start-t, -speed, -until, dan -slow: T dimulai dari -start-t saat proses
start, maju -speed kali lebih cepat sampai T = -until, lalu -slow kali.
Di luar replay, cukup pakai -open.
*/
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"saring/internal/httpmw"
	"saring/internal/model"
	"saring/internal/policy"
	"saring/internal/replay"
	"saring/internal/sim"
	"saring/internal/site"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8080", "alamat listen")
	pol := flag.String("policy", "model", "off | none | rules | rules_strong | model | hybrid")
	modelPath := flag.String("model", "model/model.json", "model JSON untuk -policy model")
	open := flag.Duration("open", 30*time.Second, "jarak dari start sampai penjualan dibuka (boleh negatif)")
	startT := flag.Int64("start-t", 0, "replay: T (ms) saat proses start; mengaktifkan jam replay")
	speed := flag.Float64("speed", 1, "replay: pengali jam selama T < -until")
	until := flag.Int64("until", math.MaxInt64, "replay: T (ms) tempat pengali berganti ke -slow")
	slow := flag.Float64("slow", 0, "replay: pengali jam sesudah -until (0 = sama dengan -speed)")
	trusted := flag.String("trusted", "127.0.0.0/8,::1/128", "prefix edge tepercaya, dipisah koma")
	stock := flag.Int("stock", 1500, "jumlah kursi")
	sections := flag.Int("sections", 20, "jumlah bagian kursi")
	flag.Parse()

	var prefixes []netip.Prefix
	for _, s := range strings.Split(*trusted, ",") {
		if s = strings.TrimSpace(s); s == "" {
			continue
		}
		p, err := netip.ParsePrefix(s)
		if err != nil {
			log.Fatalf("-trusted %q: %v", s, err)
		}
		prefixes = append(prefixes, p)
	}

	// time.Now() membawa bacaan monotonic, dan Add mempertahankannya.
	start := time.Now()
	now := httpmw.Clock{Open: start.Add(*open)}.Now
	replayClock := false
	flag.Visit(func(f *flag.Flag) { replayClock = replayClock || f.Name == "start-t" })
	if replayClock {
		sched := replay.Schedule{Fast: *speed, Until: *until, Slow: *slow}
		now = func() int64 { return sched.Advance(*startT, time.Since(start)) }
	}
	st := site.New(*stock, *sections)
	var handler http.Handler = st.Handler(now)

	var p sim.Policy
	switch *pol {
	case "off":
	case "none":
		p = sim.Allow{}
	case "rules", "rules_broad":
		p = policy.NewRules()
	case "rules_strong":
		p = policy.NewStrongRules()
	case "model", "hybrid":
		m, err := model.Load(*modelPath)
		if err != nil {
			log.Fatal(err)
		}
		if *pol == "model" {
			p = policy.NewModel(m, m.Threshold())
		} else {
			p = policy.NewHybrid(m, m.Threshold())
		}
	default:
		log.Fatalf("-policy %q tidak dikenal", *pol)
	}
	var mw *httpmw.Middleware
	if p != nil {
		mw = httpmw.New(handler, p, httpmw.Options{Now: now, TrustedProxies: prefixes})
		handler = mw
	}

	root := http.NewServeMux()
	root.HandleFunc("GET /debug/saring", func(w http.ResponseWriter, r *http.Request) {
		out := map[string]any{"t": now(), "policy": *pol}
		at, sold := st.SoldOutAt()
		out["site"] = map[string]any{"stock": st.Stock(), "remaining": st.Remaining(), "sold_out": sold, "sold_out_at": at}
		if mw != nil {
			s := mw.Stats()
			out["middleware"] = s
			out["decision_ns"] = map[string]int64{
				"count": s.Decision.Count(),
				"p50":   s.Decision.Quantile(0.5),
				"p99":   s.Decision.Quantile(0.99),
				"p999":  s.Decision.Quantile(0.999),
				"max":   s.Decision.Quantile(1),
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)
	})
	root.Handle("/", handler)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           root,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	fmt.Fprintf(os.Stderr, "site: policy=%s listen=%s T=%d\n", *pol, *addr, now())
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
