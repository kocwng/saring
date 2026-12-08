package main

import (
	"bufio"
	"context"
	"fmt"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"saring/internal/model"
	"saring/internal/replay"
	"saring/internal/sim"
)

type thrRun struct {
	Policy     string           `json:"policy"`
	Rep        int              `json:"rep"`
	Result     thrResult        `json:"result"`
	DecisionNs map[string]int64 `json:"decision_ns,omitempty"`
	Middleware map[string]int64 `json:"middleware,omitempty"`
}

type thrSummary struct {
	Policy       string  `json:"policy"`
	RPS          float64 `json:"rps_median"`
	RPSMin       float64 `json:"rps_min"`
	RPSMax       float64 `json:"rps_max"`
	P50Us        float64 `json:"p50_us"`
	P99Us        float64 `json:"p99_us"`
	P999Us       float64 `json:"p999_us"`
	HoldDecP50Ns int64   `json:"hold_decision_p50_ns_le"`
	HoldDecP99Ns int64   `json:"hold_decision_p99_ns_le"`
	Errors       int64   `json:"errors"`
}

type goBench struct {
	Name      string             `json:"name"`
	NsOp      float64            `json:"ns_op"`
	BytesOp   float64            `json:"bytes_op"`
	AllocsOp  float64            `json:"allocs_op"`
	Extra     map[string]float64 `json:"extra,omitempty"`
	Samples   int                `json:"samples"`
	nsSamples []float64
}

/*
bench menjalankan site sebagai proses anak untuk setiap policy, berselang-
seling antar policy di setiap pengulangan (off, none, rules, model, off, ...)
supaya drift suhu atau beban mesin tidak menumpuk di satu policy. Setiap run
memakai site baru, didahului pemanasan yang tidak diukur.
*/
func bench(ctx context.Context, cfg config, tr trace, siteBin, gobenchPath string, e2e bool, out string) error {
	pols := joinPolicies(cfg.Policies)
	warm, meas := throughputSlice(tr.recs, cfg)
	log.Printf("throughput: %d request per run dari T=%d ms, %d pemanasan, %d koneksi", len(meas), cfg.ThrFrom, len(warm), cfg.Conns)

	var runs []thrRun
	for rep := 1; rep <= cfg.Reps; rep++ {
		for _, p := range pols {
			sp, err := startSite(ctx, siteBin, "-policy", p, "-model", cfg.ModelPath, "-open", "0s")
			if err != nil {
				return err
			}
			r, d, err := func() (thrResult, debugInfo, error) {
				defer sp.stop()
				if _, err := runThroughput(sp.addr, warm, cfg.Conns); err != nil {
					return thrResult{}, debugInfo{}, err
				}
				r, err := runThroughput(sp.addr, meas, cfg.Conns)
				if err != nil {
					return r, debugInfo{}, err
				}
				d, err := fetchDebug(sp.addr)
				return r, d, err
			}()
			if err != nil {
				return err
			}
			runs = append(runs, thrRun{Policy: p, Rep: rep, Result: r, DecisionNs: d.DecisionNs, Middleware: d.Middleware})
			log.Printf("rep %d %-5s %8.0f req/s  p50 %6.0f µs  p99 %6.0f µs  p99.9 %6.0f µs  err %d",
				rep, p, r.RPS, r.LatencyUs.P50, r.LatencyUs.P99, r.LatencyUs.P999, r.Errors)
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
	}
	summary := summarize(runs, pols)

	var gb []goBench
	if gobenchPath != "" {
		var err error
		if gb, err = parseGoBench(gobenchPath); err != nil {
			return err
		}
	}

	res := map[string]any{
		"machine":          machine(),
		"config":           cfg,
		"throughput":       summary,
		"throughput_runs":  runs,
		"middleware_bench": gb,
	}

	if e2e {
		rep, err := endToEnd(ctx, cfg, tr, siteBin)
		if err != nil {
			return err
		}
		res["e2e"] = rep
		defer printE2E(rep)
	}
	if err := writeJSON(out, res); err != nil {
		return err
	}
	printThroughput(summary, gb)
	log.Printf("hasil ditulis ke %s", out)
	return nil
}

func summarize(runs []thrRun, pols []string) []thrSummary {
	var out []thrSummary
	for _, p := range pols {
		var rps, p50, p99, p999 []float64
		var d50, d99 []int64
		var errs int64
		for _, r := range runs {
			if r.Policy != p {
				continue
			}
			rps = append(rps, r.Result.RPS)
			p50 = append(p50, r.Result.LatencyUs.P50)
			p99 = append(p99, r.Result.LatencyUs.P99)
			p999 = append(p999, r.Result.LatencyUs.P999)
			errs += r.Result.Errors
			if r.DecisionNs != nil {
				d50 = append(d50, r.DecisionNs["p50"])
				d99 = append(d99, r.DecisionNs["p99"])
			}
		}
		if len(rps) == 0 {
			continue
		}
		s := thrSummary{Policy: p, RPS: med(rps), RPSMin: slices.Min(rps), RPSMax: slices.Max(rps),
			P50Us: med(p50), P99Us: med(p99), P999Us: med(p999), Errors: errs}
		if len(d50) > 0 {
			slices.Sort(d50)
			slices.Sort(d99)
			s.HoldDecP50Ns, s.HoldDecP99Ns = d50[len(d50)/2], d99[len(d99)/2]
		}
		out = append(out, s)
	}
	return out
}

func med(v []float64) float64 {
	s := slices.Clone(v)
	slices.Sort(s)
	return s[len(s)/2]
}

/*
parseGoBench membaca output go test -bench. Kalau satu benchmark muncul
beberapa kali (-count), yang diambil median ns/op beserta metrik lain dari
baris yang sama.
*/
func parseGoBench(path string) ([]goBench, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	byName := map[string][]goBench{}
	var order []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 4 || !strings.HasPrefix(fields[0], "Benchmark") {
			continue
		}
		name := fields[0]
		if i := strings.LastIndexByte(name, '-'); i > 0 {
			name = name[:i]
		}
		g := goBench{Name: name, Extra: map[string]float64{}}
		for i := 2; i+1 < len(fields); i += 2 {
			v, err := strconv.ParseFloat(fields[i], 64)
			if err != nil {
				continue
			}
			switch unit := fields[i+1]; unit {
			case "ns/op":
				g.NsOp = v
			case "B/op":
				g.BytesOp = v
			case "allocs/op":
				g.AllocsOp = v
			default:
				g.Extra[unit] = v
			}
		}
		if _, ok := byName[name]; !ok {
			order = append(order, name)
		}
		byName[name] = append(byName[name], g)
	}
	var out []goBench
	for _, n := range order {
		gs := byName[n]
		slices.SortFunc(gs, func(a, b goBench) int { return cmpFloat(a.NsOp, b.NsOp) })
		g := gs[len(gs)/2]
		g.Samples = len(gs)
		out = append(out, g)
	}
	return out, sc.Err()
}

func cmpFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

type e2eReport struct {
	Seed       int64          `json:"seed"`
	Note       string         `json:"note"`
	Sim        setStats       `json:"sim_model"`
	SimSeats   map[string]int `json:"sim_seats"`
	Direct     setStats       `json:"direct_full"`
	HTTP       setStats       `json:"http_full_exact_clock"`
	HTTPSeats  map[string]int `json:"http_full_seats"`
	Mapping    overlap        `json:"mapping_check"`
	Reactivity overlap        `json:"sim_vs_http_replay"`
	SimOnly    simOnly        `json:"sim_only"`
	Window     windowReport   `json:"window"`
}

// endToEnd menjalankan keempat cara memutar war (lihat e2e.go) dan membandingkannya.
func endToEnd(ctx context.Context, cfg config, tr trace, siteBin string) (e2eReport, error) {
	m, err := model.Load(cfg.ModelPath)
	if err != nil {
		return e2eReport{}, err
	}
	rep := e2eReport{Seed: cfg.Seed, Note: "challenged = dapat challenge pada Hold sebelum kursi habis"}

	log.Printf("e2e: cmd/war dengan policy model")
	simSet, simW, o := simWar(cfg.Seed, m)
	rep.Sim = statsOf(simSet, simW)
	rep.SimSeats = map[string]int{"human": o.SeatsHuman, "bot": o.SeatsBot}

	log.Printf("e2e: trace penuh langsung ke policy")
	direct := replayDirect(tr.recs, newModel(m))
	rep.Direct = statsOf(direct.set(), tr.war)

	log.Printf("e2e: trace penuh lewat net/http + middleware + site, jam = T trace")
	start := time.Now()
	full := replayHTTP(tr.recs, newModel(m))
	log.Printf("e2e: %d request in-process dalam %.1f s", len(tr.recs), time.Since(start).Seconds())
	rep.HTTP = statsOf(full.set(), tr.war)
	rep.HTTPSeats = seats(full.seatHolder, tr.war)
	rep.Mapping = compare("direct", direct.set(), "http_exact_clock", full.set(), tr.war)
	rep.Reactivity = compare("sim_model", simSet, "http_exact_clock", full.set(), tr.war)
	rep.SimOnly = explainSimOnly(simSet, full.set(), simW, tr.recs)

	win := window(tr.recs, cfg.From, cfg.To)
	sched := cfg.schedule()
	log.Printf("e2e: jendela T=[%d, %d) ms, %d request: in-process dengan jam trace", win[0].T, cfg.To, len(win))
	exact := replayHTTP(win, newModel(m))

	// Site mulai 3 detik (jam dinding) sebelum request pertama jendela.
	startT := win[0].T - int64(3000*sched.SpeedAt(win[0].T))
	log.Printf("e2e: lewat TCP, jam x%g sampai T=%d lalu x%g, perkiraan %.0f s",
		sched.Fast, sched.Until, sched.SpeedAt(sched.Until), sched.Wall(win[0].T, win[len(win)-1].T).Seconds())
	sp, err := startSite(ctx, siteBin, "-policy", "model", "-model", cfg.ModelPath,
		"-start-t", strconv.FormatInt(startT, 10), "-speed", strconv.FormatFloat(sched.Fast, 'g', -1, 64),
		"-until", strconv.FormatInt(sched.Until, 10), "-slow", strconv.FormatFloat(sched.SpeedAt(sched.Until), 'g', -1, 64))
	if err != nil {
		return rep, err
	}
	r, err := runTimed(ctx, sp.addr, win, sched, cfg.Conns)
	if err != nil {
		sp.stop()
		return rep, err
	}
	d, err := fetchDebug(sp.addr)
	sp.stop()
	if err != nil {
		return rep, err
	}
	rep.Window = timedReport(r, d, exact, tr)
	rep.Window.From, rep.Window.To, rep.Window.Schedule = win[0].T, cfg.To, sched
	rep.Window.VsSim = compare("sim_model", simSet, "network_real_clock", r.challenged.before(d.Site.SoldOutAt, d.Site.SoldOut), tr.war)
	return rep, nil
}

/*
simOnly menjelaskan session yang di-challenge di cmd/war tapi tidak di
replay. Di cmd/war, bot yang kena challenge merotasi cookie dan session
barunya bisa kena lagi; trace sim.Allow tidak berisi rotasi karena challenge,
jadi session itu tidak pernah mengirim Hold di replay.
*/
type simOnly struct {
	Sessions          int `json:"sessions"`
	Bots              int `json:"bots"`
	Humans            int `json:"humans"`
	NoHoldInReplay    int `json:"no_hold_in_replay"`
	HeldButNotFlagged int `json:"held_in_replay_not_flagged"`
}

func explainSimOnly(simSet, replaySet map[uint32]struct{}, simW *sim.War, recs []replay.Record) simOnly {
	held := map[uint32]struct{}{}
	for i := range recs {
		if recs[i].Route == sim.Hold {
			held[recs[i].Session] = struct{}{}
		}
	}
	var s simOnly
	for sid := range simSet {
		if _, ok := replaySet[sid]; ok {
			continue
		}
		s.Sessions++
		if simW.Info(sid).Label == 0 {
			s.Humans++
		} else {
			s.Bots++
		}
		if _, ok := held[sid]; ok {
			s.HeldButNotFlagged++
		} else {
			s.NoHoldInReplay++
		}
	}
	return s
}

func printThroughput(s []thrSummary, gb []goBench) {
	fmt.Printf("\nHTTP lewat loopback (median dari beberapa run)\n")
	fmt.Printf("%-7s %10s %16s %9s %9s %9s %14s\n", "policy", "req/s", "range", "p50", "p99", "p99.9", "Check Hold p99")
	for _, r := range s {
		dec := "-"
		if r.HoldDecP99Ns > 0 {
			dec = fmt.Sprintf("<= %.1f µs", float64(r.HoldDecP99Ns+1)/1000)
		}
		fmt.Printf("%-7s %10.0f %16s %7.0fµs %7.0fµs %7.0fµs %14s\n", r.Policy, r.RPS,
			fmt.Sprintf("%.0f..%.0f", r.RPSMin, r.RPSMax), r.P50Us, r.P99Us, r.P999Us, dec)
	}
	if len(gb) > 0 {
		fmt.Printf("\nMiddleware saja (go test -bench, httptest, satu goroutine)\n")
		fmt.Printf("%-28s %10s %10s %10s\n", "benchmark", "ns/op", "B/op", "allocs/op")
		for _, g := range gb {
			fmt.Printf("%-28s %10.1f %10.0f %10.0f\n", g.Name, g.NsOp, g.BytesOp, g.AllocsOp)
		}
	}
}

func printE2E(r e2eReport) {
	fmt.Printf("\nEnd-to-end, war %d, policy model (session yang di-challenge sebelum kursi habis)\n", r.Seed)
	row := func(name string, s setStats) {
		fmt.Printf("  %-34s %6d session  (manusia %d, bot %d)\n", name, s.Sessions, s.Humans, s.Bots)
	}
	row("cmd/war (reaktif)", r.Sim)
	row("trace penuh, langsung ke policy", r.Direct)
	row("trace penuh, lewat HTTP, jam trace", r.HTTP)
	row(fmt.Sprintf("T [%ds, %ds), lewat HTTP, jam trace", r.Window.From/1000, r.Window.To/1000), r.Window.Exact)
	row(fmt.Sprintf("T sama, TCP + jam dinding x%g/x%g", r.Window.Schedule.Fast, r.Window.Schedule.SpeedAt(r.Window.Schedule.Until)), r.Window.Network)
	ov := func(o overlap) {
		fmt.Printf("  %-18s vs %-20s sama %5d, hanya kiri %4d, hanya kanan %4d, Jaccard %.3f\n",
			o.A, o.B, o.Both, o.OnlyA, o.OnlyB, o.Jaccard)
	}
	ov(r.Mapping)
	ov(r.Reactivity)
	fmt.Printf("    hanya di cmd/war: %d (bot %d, manusia %d); %d tidak pernah mengirim Hold di trace replay, %d mengirim Hold tapi tidak dinilai bot\n",
		r.SimOnly.Sessions, r.SimOnly.Bots, r.SimOnly.Humans, r.SimOnly.NoHoldInReplay, r.SimOnly.HeldButNotFlagged)
	ov(r.Window.Timing)
	ov(r.Window.VsSim)
	t := r.Window.Timed
	fmt.Printf("  replay jaringan: %d request dalam %.1f s, telat kirim p50 %.1f ms, p99 %.1f ms, max %.1f ms (waktu simulasi), error %d\n",
		t.Requests, t.Seconds, t.LateSimMs.P50, t.LateSimMs.P99, t.LateSimMs.Max, t.Errors)
}
