/*
pages menulis docs/data.js untuk halaman replay di GitHub Pages.

	go run ./cmd/pages -model model/model.json -out docs/data.js

Isinya tiga hal, semuanya dari simulator dan model yang sama dengan README:

 1. Untuk setiap war uji dan setiap policy: kapan setiap kursi terjual, di
    bagian mana, dan ke siapa (manusia atau keluarga bot), plus kapan setiap
    session pertama kali kena challenge. Halaman memutar ulang ini sebagai
    peta kursi yang terisi.
 2. Beberapa session dari war 14 dengan policy model, lengkap dengan semua
    request-nya dan skor model di setiap Hold. Session dipilih dengan aturan
    tetap di pickSessions, bukan dipilih tangan.
 3. Ringkasan dari results/train-report.json (leave-one-family-out, recall
    per keluarga) supaya halaman tidak perlu membaca file lain.
*/
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"saring/internal/features"
	"saring/internal/model"
	"saring/internal/policy"
	"saring/internal/sim"
	"saring/internal/warset"
)

var policies = []string{"none", "rules_broad", "rules_strong", "model"}

// cls: 0 manusia, 1..4 keluarga bot. Urutannya dipakai juga di halaman.
var families = []string{"human", "script", "headless", "farm", "mimic"}

func cls(family string) int {
	if i := slices.Index(families, family); i >= 0 {
		return i
	}
	return 0
}

type runData struct {
	SoldOutMs        int64 `json:"soldOutMs"`
	SeatsHuman       int   `json:"seatsHuman"`
	SeatsBot         int   `json:"seatsBot"`
	HumansChallenged int   `json:"humansChallenged"`
	HumansGotSeat    int   `json:"humansGotSeat"`
	BotsChallenged   int   `json:"botsChallenged"`
	// Seats: "dt,section,cls;" dengan dt selisih ms dari kursi sebelumnya.
	Seats string `json:"seats"`
	// Chal: "dt,cls;" untuk challenge pertama setiap session.
	Chal string `json:"chal"`
}

func main() {
	modelPath := flag.String("model", "model/model.json", "model JSON")
	report := flag.String("report", "results/train-report.json", "laporan training")
	wars := flag.String("wars", "11-16", "war uji")
	focus := flag.Int64("focus", 14, "war untuk contoh session")
	out := flag.String("out", "docs/data.js", "file keluaran")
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
	}

	runs := map[string]map[string]runData{}
	for _, seed := range seeds {
		key := strconv.FormatInt(seed, 10)
		runs[key] = map[string]runData{}
		for _, name := range policies {
			runs[key][name] = recordWar(seed, makers[name]())
			r := runs[key][name]
			log.Printf("war %d %-12s bot %d human %d challenged humans %d sold out %d ms",
				seed, name, r.SeatsBot, r.SeatsHuman, r.HumansChallenged, r.SoldOutMs)
		}
	}

	sessions := pickSessions(*focus, m)

	rep, err := os.ReadFile(*report)
	if err != nil {
		log.Fatal(err)
	}
	var tr struct {
		Threshold struct {
			HGB struct {
				Threshold float64 `json:"threshold"`
			} `json:"hgb"`
		} `json:"threshold"`
		LOFO []struct {
			Family   string  `json:"family"`
			Unseen   float64 `json:"recall_unseen"`
			Full     float64 `json:"recall_full_model"`
			TestSess int     `json:"test_sessions"`
			HumanFPR float64 `json:"test_human_fpr"`
		} `json:"leave_one_family_out"`
	}
	if err := json.Unmarshal(rep, &tr); err != nil {
		log.Fatal(err)
	}

	data := map[string]any{
		"threshold": m.Threshold(),
		"trees":     m.NumTrees(),
		"wars":      seeds,
		"focus":     *focus,
		"policies":  policies,
		"families":  families,
		"runs":      runs,
		"sessions":  sessions,
		"lofo":      tr.LOFO,
	}
	b, err := json.Marshal(data)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		log.Fatal(err)
	}
	js := "/* Dibuat oleh go run ./cmd/pages. Jangan diedit tangan. */\nwindow.SARING = " + string(b) + ";\n"
	if err := os.WriteFile(*out, []byte(js), 0o644); err != nil {
		log.Fatal(err)
	}
	log.Printf("%s: %d KB", *out, len(js)/1024)
}

// recordWar menjalankan satu war dan mencatat setiap kursi dan challenge.
func recordWar(seed int64, p sim.Policy) runData {
	war := sim.New(sim.DefaultConfig(seed))
	var seats, chal strings.Builder
	var lastSeat, lastChal int64
	seen := map[uint32]bool{}
	var r runData
	war.Trace = func(req *sim.Request, st sim.Status) {
		if req.Route != sim.Hold {
			return
		}
		info := war.Info(req.Session)
		switch st {
		case sim.OK:
			fmt.Fprintf(&seats, "%d,%d,%d;", req.T-lastSeat, req.Section, cls(info.Family))
			lastSeat = req.T
		case sim.Challenged:
			if seen[req.Session] {
				return
			}
			seen[req.Session] = true
			fmt.Fprintf(&chal, "%d,%d;", req.T-lastChal, cls(info.Family))
			lastChal = req.T
			if info.Label == 0 {
				r.HumansChallenged++
			} else {
				r.BotsChallenged++
			}
		}
	}
	o := war.Run(p)
	r.SoldOutMs = o.SoldOutMs
	r.SeatsHuman, r.SeatsBot = o.SeatsHuman, o.SeatsBot
	r.HumansGotSeat = o.HumansGotSeat
	r.Seats = strings.TrimSuffix(seats.String(), ";")
	r.Chal = strings.TrimSuffix(chal.String(), ";")
	/*
		Hitungan dari Trace harus sama dengan Outcome simulator. Kalau tidak,
		halaman akan menampilkan angka yang berbeda dari README.
	*/
	if r.HumansChallenged != o.HumanSessionsChallenged {
		log.Fatalf("war %d: humans challenged %d, outcome %d", seed, r.HumansChallenged, o.HumanSessionsChallenged)
	}
	if n := strings.Count(r.Seats, ";") + 1; r.Seats != "" && n != o.SeatsHuman+o.SeatsBot {
		log.Fatalf("war %d: %d kursi tercatat, outcome %d", seed, n, o.SeatsHuman+o.SeatsBot)
	}
	return r
}

type holdScore struct {
	T      int64               `json:"t"`
	Score  float64             `json:"score"`
	Status string              `json:"status"`
	X      map[string]*float64 `json:"x"`
}

type sessionOut struct {
	Key     string      `json:"key"`
	Family  string      `json:"family"`
	Persona string      `json:"persona"`
	UA      string      `json:"ua"`
	ASN     string      `json:"asn"`
	AL      bool        `json:"acceptLanguage"`
	Headers bool        `json:"browserHeaders"`
	Holds   []holdScore `json:"holds"`
	// Req: "t,route,status;" untuk semua request session ini.
	Req string `json:"req"`
}

// Feature yang ditampilkan di halaman. Sisanya tetap dipakai model.
var shown = []int{
	features.SinceSeatsLog, features.GapLogMean, features.GapLogStd,
	features.FirstSeenS, features.BeaconsPerS, features.MousePerS,
	features.TouchPerS, features.AssetsPerPage, features.Pages,
	features.Req5s, features.ASNMobile, features.ASNDatacenter,
}

type sessState struct {
	info      sim.SessionInfo
	client    sim.Client
	holds     []holdScore
	maxScore  float64
	seat      bool
	chal      bool
	firstMain sim.Route
	mainSeen  bool
}

/*
pickSessions menjalankan war fokus dengan policy model dua kali. Run pertama
mencatat skor setiap Hold untuk semua session, lalu memilih contoh dengan
aturan tetap. Run kedua mengulang war yang sama persis (seed dan policy sama,
jadi id session juga sama) dan merekam semua request session yang terpilih.
*/
func pickSessions(seed int64, m *model.Model) []sessionOut {
	all := map[uint32]*sessState{}
	war := sim.New(sim.DefaultConfig(seed))
	pol := policy.NewModel(m, m.Threshold())
	pol.OnScore = func(req *sim.Request, x *[features.N]float64, p float64) {
		s := get(all, war, req)
		h := holdScore{T: req.T, Score: p, X: map[string]*float64{}}
		for _, i := range shown {
			if v := x[i]; !math.IsNaN(v) {
				h.X[features.Names[i]] = &v
			} else {
				h.X[features.Names[i]] = nil
			}
		}
		s.holds = append(s.holds, h)
		s.maxScore = max(s.maxScore, p)
	}
	war.Trace = func(req *sim.Request, st sim.Status) {
		s := get(all, war, req)
		if req.Route.Main() && !s.mainSeen {
			s.mainSeen, s.firstMain = true, req.Route
		}
		if req.Route != sim.Hold {
			return
		}
		if n := len(s.holds); n > 0 && s.holds[n-1].T == req.T {
			s.holds[n-1].Status = statusName(st)
		}
		s.seat = s.seat || st == sim.OK
		s.chal = s.chal || st == sim.Challenged
	}
	war.Run(pol)

	ids := make([]uint32, 0, len(all))
	for id, s := range all {
		if len(s.holds) > 0 {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)

	/*
		Aturan pemilihan. "median" berarti session dengan skor maksimum di
		tengah semua kandidat, supaya contohnya wajar, bukan yang paling ekstrem.
	*/
	type rule struct {
		key  string
		ok   func(*sessState) bool
		pick string // "median", "max", "min"
	}
	rules := []rule{
		{"fan", func(s *sessState) bool { return s.info.Persona == "fan_ready" && s.seat }, "median"},
		{"fp", func(s *sessState) bool { return s.info.Label == 0 && s.chal }, "max"},
		{"auto_refresh", func(s *sessState) bool { return s.info.Persona == "auto_refresh" && s.seat }, "max"},
		{"cold", func(s *sessState) bool {
			return s.info.Family == "script" && s.firstMain == sim.Hold && s.chal
		}, "median"},
		{"farm", func(s *sessState) bool { return s.info.Family == "farm" && s.chal }, "median"},
		{"mimic", func(s *sessState) bool { return s.info.Family == "mimic" && s.seat && !s.chal }, "median"},
	}
	chosen := map[uint32]string{}
	var order []uint32
	for _, r := range rules {
		var cand []uint32
		for _, id := range ids {
			if r.ok(all[id]) {
				if _, taken := chosen[id]; !taken {
					cand = append(cand, id)
				}
			}
		}
		if len(cand) == 0 {
			log.Fatalf("tidak ada kandidat untuk %s", r.key)
		}
		slices.SortStableFunc(cand, func(a, b uint32) int {
			return cmpFloat(all[a].maxScore, all[b].maxScore)
		})
		var id uint32
		switch r.pick {
		case "median":
			id = cand[len(cand)/2]
		case "max":
			id = cand[len(cand)-1]
		default:
			id = cand[0]
		}
		chosen[id] = r.key
		order = append(order, id)
		log.Printf("session %-12s %d kandidat, skor maks %.4f", r.key, len(cand), all[id].maxScore)
	}

	// Run kedua: rekam semua request dari session terpilih.
	reqs := map[uint32]*strings.Builder{}
	for _, id := range order {
		reqs[id] = &strings.Builder{}
	}
	war2 := sim.New(sim.DefaultConfig(seed))
	pol2 := policy.NewModel(m, m.Threshold())
	var check []float64
	pol2.OnScore = func(req *sim.Request, _ *[features.N]float64, p float64) {
		if _, ok := chosen[req.Session]; ok {
			check = append(check, p)
		}
	}
	war2.Trace = func(req *sim.Request, st sim.Status) {
		if b, ok := reqs[req.Session]; ok {
			fmt.Fprintf(b, "%d,%d,%d;", req.T, req.Route, st)
		}
	}
	war2.Run(pol2)
	n := 0
	for _, id := range order {
		n += len(all[id].holds)
	}
	if len(check) != n {
		log.Fatalf("run kedua berbeda: %d Hold, run pertama %d", len(check), n)
	}

	var res []sessionOut
	for _, id := range order {
		s := all[id]
		res = append(res, sessionOut{
			Key: chosen[id], Family: s.info.Family, Persona: s.info.Persona,
			UA: s.client.UA.String(), ASN: asnName(s.client.ASN),
			AL: s.client.AcceptLanguage, Headers: s.client.BrowserHeaders,
			Holds: s.holds, Req: strings.TrimSuffix(reqs[id].String(), ";"),
		})
	}
	return res
}

func get(all map[uint32]*sessState, war *sim.War, req *sim.Request) *sessState {
	s, ok := all[req.Session]
	if !ok {
		s = &sessState{info: war.Info(req.Session), client: *req.Client}
		all[req.Session] = s
	}
	return s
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

func statusName(st sim.Status) string {
	return [...]string{"ok", "conflict", "sold_out", "challenged"}[st]
}

func asnName(a sim.ASN) string {
	return [...]string{"residential", "mobile", "datacenter"}[a]
}
