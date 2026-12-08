/*
loadgen merekam request dari satu war simulasi (dijalankan dengan sim.Allow
supaya tidak ada yang di-challenge) lalu memutarnya ulang lewat HTTP ke
cmd/site. Setiap session simulasi dikirim dengan cookie sid = id session
simulasi, dan atribut client dikirim sebagai header edge, jadi middleware
melihat session dan client yang sama dengan simulator.

Mode:

	throughput  -n request secepat mungkin lewat -c koneksi ke site di -addr,
	            tanpa peduli waktu asli. Melaporkan req/s dan latency.
	timed       memutar jendela trace [-from, -to) sesuai waktu aslinya, ke site
	            di -addr. Waktu dipadatkan -speed kali sebelum T = -until dan
	            -slow kali sesudahnya (lihat replay.Schedule). Site harus
	            dijalankan dengan jam replay yang sama, misalnya
	            site -start-t -660000 -speed 20 -until -60000 -slow 3.
	bench       menjalankan cmd/site sendiri (-site) untuk tiap policy,
	            mengukur throughput beberapa kali berselang-seling, lalu cek
	            end-to-end terhadap simulator. Hasil ke -out.

	go build -o bin/site ./cmd/site
	go run ./cmd/loadgen -mode bench -site bin/site -out results/http-bench.json
*/
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"saring/internal/model"
	"saring/internal/replay"
	"saring/internal/sim"
)

type config struct {
	Seed      int64   `json:"seed"`
	Conns     int     `json:"conns"`
	N         int     `json:"requests_per_run"`
	Warm      int     `json:"warmup_requests"`
	ThrFrom   int64   `json:"throughput_from_ms"`
	From      int64   `json:"timed_from_ms"`
	To        int64   `json:"timed_to_ms"`
	Speed     float64 `json:"timed_speed"`
	Until     int64   `json:"timed_until_ms"`
	Slow      float64 `json:"timed_slow"`
	Reps      int     `json:"reps"`
	Policies  string  `json:"policies"`
	ModelPath string  `json:"model"`
}

func main() {
	var cfg config
	mode := flag.String("mode", "bench", "throughput | timed | bench")
	addr := flag.String("addr", "127.0.0.1:8080", "alamat site untuk mode throughput dan timed")
	flag.Int64Var(&cfg.Seed, "seed", 11, "seed war yang direkam")
	flag.IntVar(&cfg.Conns, "c", 64, "jumlah koneksi (worker) bersamaan")
	flag.IntVar(&cfg.N, "n", 600_000, "jumlah request per run throughput")
	flag.IntVar(&cfg.Warm, "warm", 20_000, "request pemanasan sebelum run throughput (tidak diukur)")
	flag.Int64Var(&cfg.ThrFrom, "throughput-from", -60_000, "T (ms) awal jendela trace untuk throughput")
	flag.Int64Var(&cfg.From, "from", -1_000_000, "T (ms) awal jendela mode timed (default: awal trace)")
	flag.Int64Var(&cfg.To, "to", 30_000, "T (ms) akhir jendela mode timed")
	flag.Float64Var(&cfg.Speed, "speed", 20, "pemadatan waktu mode timed selama T < -until")
	flag.Int64Var(&cfg.Until, "until", -60_000, "T (ms) tempat pemadatan berganti ke -slow")
	flag.Float64Var(&cfg.Slow, "slow", 3, "pemadatan waktu sesudah -until")
	flag.IntVar(&cfg.Reps, "reps", 3, "pengulangan tiap policy di mode bench")
	flag.StringVar(&cfg.Policies, "policies", "off,none,rules,model", "policy yang diukur di mode bench")
	flag.StringVar(&cfg.ModelPath, "model", "model/model.json", "model JSON")
	siteBin := flag.String("site", "bin/site", "binary cmd/site untuk mode bench")
	gobench := flag.String("gobench", "", "output go test -bench BenchmarkMiddleware untuk digabung ke hasil")
	e2e := flag.Bool("e2e", true, "mode bench: jalankan cek end-to-end")
	out := flag.String("out", "results/http-bench.json", "file JSON keluaran mode bench")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Printf("merekam war %d dengan sim.Allow", cfg.Seed)
	tr := record(cfg.Seed)
	log.Printf("%d request, %d session", len(tr.recs), tr.sessions)

	switch *mode {
	case "throughput":
		warm, meas := throughputSlice(tr.recs, cfg)
		if _, err := runThroughput(*addr, warm, cfg.Conns); err != nil {
			log.Fatal(err)
		}
		r, err := runThroughput(*addr, meas, cfg.Conns)
		if err != nil {
			log.Fatal(err)
		}
		printJSON(r)
	case "timed":
		m, err := model.Load(cfg.ModelPath)
		if err != nil {
			log.Fatal(err)
		}
		win := window(tr.recs, cfg.From, cfg.To)
		r, err := runTimed(ctx, *addr, win, cfg.schedule(), cfg.Conns)
		if err != nil {
			log.Fatal(err)
		}
		d, err := fetchDebug(*addr)
		if err != nil {
			log.Fatal(err)
		}
		ref := replayHTTP(win, newModel(m))
		res := timedReport(r, d, ref, tr)
		printJSON(res)
	case "bench":
		if err := bench(ctx, cfg, tr, *siteBin, *gobench, *e2e, *out); err != nil {
			log.Fatal(err)
		}
	default:
		log.Fatalf("-mode %q tidak dikenal", *mode)
	}
}

func (c config) schedule() replay.Schedule {
	return replay.Schedule{Fast: c.Speed, Until: c.Until, Slow: c.Slow}
}

// trace adalah rekaman war dengan sim.Allow beserta war-nya untuk label session.
type trace struct {
	recs     []replay.Record
	war      *sim.War
	outcome  sim.Outcome
	sessions int
}

func record(seed int64) trace {
	w := sim.New(sim.DefaultConfig(seed))
	recs, _, o := replay.Capture(w, sim.Allow{})
	seen := map[uint32]struct{}{}
	for i := range recs {
		seen[recs[i].Session] = struct{}{}
	}
	return trace{recs: recs, war: w, outcome: o, sessions: len(seen)}
}

func throughputSlice(recs []replay.Record, cfg config) (warm, meas []replay.Record) {
	i, _ := slices.BinarySearchFunc(recs, cfg.ThrFrom, func(r replay.Record, t int64) int { return cmpInt(r.T, t) })
	lo := max(i-cfg.Warm, 0)
	hi := min(i+cfg.N, len(recs))
	return recs[lo:i], recs[i:hi]
}

func window(recs []replay.Record, from, to int64) []replay.Record {
	lo, _ := slices.BinarySearchFunc(recs, from, func(r replay.Record, t int64) int { return cmpInt(r.T, t) })
	hi, _ := slices.BinarySearchFunc(recs, to, func(r replay.Record, t int64) int { return cmpInt(r.T, t) })
	return recs[lo:hi]
}

func cmpInt(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func printJSON(v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
}

func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(v, "", "  ")
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

func machine() map[string]any {
	return map[string]any{
		"goos": runtime.GOOS, "goarch": runtime.GOARCH, "cpus": runtime.NumCPU(),
		"go": runtime.Version(), "note": "loadgen dan site di mesin yang sama, lewat loopback",
		"date": time.Now().Format(time.RFC3339),
	}
}

func joinPolicies(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
