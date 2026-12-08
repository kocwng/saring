/*
war memutar ulang war uji dengan beberapa policy dan mencatat siapa yang
mendapat kursi. Ini evaluasi yang paling dekat dengan pertanyaan aslinya:
kalau middleware ini dipasang, berapa kursi yang masih jatuh ke calo, dan
berapa manusia yang ikut kena challenge?

	go run ./cmd/war -wars 11-16 -model model/model.json -out results/wars.json

Dengan -stock kursi bisa diperbanyak supaya war tidak habis dalam 8 detik.
Di war yang cepat, challenge praktis sama dengan ban, karena kursi sudah habis
sebelum challenge selesai dijawab.
*/
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"time"

	"saring/internal/model"
	"saring/internal/policy"
	"saring/internal/sim"
	"saring/internal/warset"
)

/*
watch membungkus Policy: mengukur waktu Check untuk setiap Hold dan mencatat
session mana yang pernah di-challenge, supaya recall bisa dihitung per operator.
*/
type watch struct {
	sim.Policy
	ns   []int64
	held map[uint32]bool // session yang pernah Hold -> pernah di-challenge
}

func (w *watch) Check(req *sim.Request) bool {
	if req.Route != sim.Hold {
		return w.Policy.Check(req)
	}
	start := time.Now()
	ok := w.Policy.Check(req)
	w.ns = append(w.ns, time.Since(start).Nanoseconds())
	w.held[req.Session] = w.held[req.Session] || ok
	return ok
}

type opStat struct {
	Family   string `json:"family"`
	Operator int    `json:"operator"`
	Sessions int    `json:"sessions"` // session yang pernah Hold
	Flagged  int    `json:"flagged"`  // session yang pernah di-challenge
}

type runOut struct {
	Policy      string      `json:"policy"`
	War         int64       `json:"war"`
	Stock       int         `json:"stock"`
	Outcome     sim.Outcome `json:"outcome"`
	WallMs      float64     `json:"wall_ms"`
	HoldCheckNs struct {
		P50 int64 `json:"p50"`
		P99 int64 `json:"p99"`
		Max int64 `json:"max"`
	} `json:"hold_check_ns"`
	Operators  []opStat         `json:"operators"`
	RulesFired map[string]int64 `json:"rules_fired,omitempty"`
}

var order = []string{"none", "rules_broad", "rules_strong", "model", "hybrid"}

func main() {
	wars := flag.String("wars", "11-16", "war seed uji")
	modelPath := flag.String("model", "model/model.json", "model JSON")
	stock := flag.Int("stock", 0, "jumlah order (0 = default simulator)")
	out := flag.String("out", "results/wars.json", "file JSON keluaran")
	flag.Parse()

	seeds, err := warset.Parse(*wars)
	if err != nil {
		log.Fatal(err)
	}
	m, err := model.Load(*modelPath)
	if err != nil {
		log.Fatal(err)
	}
	makers := map[string]func() sim.Policy{
		"none":         func() sim.Policy { return sim.Allow{} },
		"rules_broad":  func() sim.Policy { return policy.NewRules() },
		"rules_strong": func() sim.Policy { return policy.NewStrongRules() },
		"model":        func() sim.Policy { return policy.NewModel(m, m.Threshold()) },
		"hybrid":       func() sim.Policy { return policy.NewHybrid(m, m.Threshold()) },
	}

	var runs []runOut
	for _, seed := range seeds {
		for _, name := range order {
			cfg := sim.DefaultConfig(seed)
			if *stock > 0 {
				cfg.Stock = *stock
			}
			war := sim.New(cfg)
			w := &watch{Policy: makers[name](), held: map[uint32]bool{}}
			start := time.Now()
			o := war.Run(w)
			r := runOut{Policy: name, War: seed, Stock: cfg.Stock, Outcome: o,
				WallMs: float64(time.Since(start).Microseconds()) / 1000}
			if len(w.ns) > 0 {
				slices.Sort(w.ns)
				r.HoldCheckNs.P50 = w.ns[len(w.ns)/2]
				r.HoldCheckNs.P99 = w.ns[len(w.ns)*99/100]
				r.HoldCheckNs.Max = w.ns[len(w.ns)-1]
			}
			r.Operators = operators(war, w.held)
			if rp, ok := w.Policy.(*policy.Rules); ok {
				per, total := rp.Fired()
				r.RulesFired = map[string]int64{"total": total}
				for i := range policy.NumRules {
					r.RulesFired[policy.Rule(i).String()] = per[i]
				}
			}
			runs = append(runs, r)
			log.Printf("war %d %-12s bot seats %4d/%d  humans challenged %4d  %.0f ms",
				seed, name, o.SeatsBot, o.Stock, o.HumanSessionsChallenged, r.WallMs)
		}
	}

	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		log.Fatal(err)
	}
	b, err := json.MarshalIndent(map[string]any{
		"model_threshold": m.Threshold(),
		"model_trees":     m.NumTrees(),
		"stock_flag":      *stock,
		"runs":            runs,
	}, "", "  ")
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(*out, b, 0o644); err != nil {
		log.Fatal(err)
	}
	summary(runs)
}

// operators menjumlahkan session bot yang pernah Hold per operator.
func operators(war *sim.War, held map[uint32]bool) []opStat {
	type key struct {
		fam string
		op  int
	}
	agg := map[key]*opStat{}
	for sess, flagged := range held {
		info := war.Info(sess)
		if info.Label != 1 {
			continue
		}
		k := key{info.Family, info.Operator}
		s := agg[k]
		if s == nil {
			s = &opStat{Family: info.Family, Operator: info.Operator}
			agg[k] = s
		}
		s.Sessions++
		if flagged {
			s.Flagged++
		}
	}
	out := make([]opStat, 0, len(agg))
	for _, s := range agg {
		out = append(out, *s)
	}
	slices.SortFunc(out, func(a, b opStat) int {
		if a.Family != b.Family {
			if a.Family < b.Family {
				return -1
			}
			return 1
		}
		return a.Operator - b.Operator
	})
	return out
}

func summary(runs []runOut) {
	fams := []string{"script", "headless", "farm", "mimic"}
	var seeds []int64
	for _, r := range runs {
		if !slices.Contains(seeds, r.War) {
			seeds = append(seeds, r.War)
		}
	}
	fmt.Printf("\nkursi ke bot per war (stok %d)\n%-13s", runs[0].Stock, "policy")
	for _, s := range seeds {
		fmt.Printf(" %7s", fmt.Sprintf("war%d", s))
	}
	fmt.Printf(" %8s\n", "median")
	for _, name := range order {
		fmt.Printf("%-13s", name)
		var v []float64
		for _, r := range runs {
			if r.Policy == name {
				x := float64(r.Outcome.SeatsBot) / float64(r.Outcome.Stock)
				v = append(v, x)
				fmt.Printf(" %6.1f%%", x*100)
			}
		}
		fmt.Printf(" %7.1f%%\n", median(v)*100)
	}

	fmt.Printf("\n%-13s %8s %8s %8s %8s %10s %10s %11s %9s %9s\n", "median", "script", "headless", "farm", "mimic",
		"manusia", "tanpa", "rec. op.", "hold", "hold")
	fmt.Printf("%-13s %8s %8s %8s %8s %10s %10s %11s %9s %9s\n", "", "", "", "", "", "chall.", "kursi", "farm/mimic", "p50", "p99")
	for _, name := range order {
		fam := map[string][]float64{}
		var chall, noSeat, p50, p99 []float64
		opRec := map[string][]float64{}
		for _, r := range runs {
			if r.Policy != name {
				continue
			}
			o := r.Outcome
			for _, f := range fams {
				fam[f] = append(fam[f], float64(o.Families[f].Seats)/float64(o.Stock))
			}
			chall = append(chall, float64(o.HumanSessionsChallenged))
			noSeat = append(noSeat, float64(o.HumansChallengedNoSeat))
			p50 = append(p50, float64(r.HoldCheckNs.P50))
			p99 = append(p99, float64(r.HoldCheckNs.P99))
			for _, op := range r.Operators {
				opRec[op.Family] = append(opRec[op.Family], float64(op.Flagged)/float64(op.Sessions))
			}
		}
		fmt.Printf("%-13s %7.1f%% %7.1f%% %7.1f%% %7.1f%% %10.1f %10.1f %5.2f/%-5.2f %7.1fµs %7.1fµs\n", name,
			median(fam["script"])*100, median(fam["headless"])*100, median(fam["farm"])*100, median(fam["mimic"])*100,
			median(chall), median(noSeat), median(opRec["farm"]), median(opRec["mimic"]),
			median(p50)/1000, median(p99)/1000)
	}
	fmt.Println("\nmedian = rata-rata dua nilai tengah kalau jumlah war genap; rec. op. = median recall per operator")
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := slices.Clone(v)
	slices.Sort(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}
