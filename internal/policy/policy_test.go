package policy

import (
	"math"
	"testing"

	"saring/internal/features"
	"saring/internal/sim"
)

var (
	human  = &sim.Client{IP: 0x0A000105, ASN: sim.Residential, UA: sim.Chrome, AcceptLanguage: true, BrowserHeaders: true}
	script = &sim.Client{IP: 0xC0A80A07, ASN: sim.Datacenter, UA: sim.PythonRequests}
	vpn    = &sim.Client{IP: 0x0B000001, ASN: sim.Datacenter, UA: sim.Firefox, AcceptLanguage: true, BrowserHeaders: true}
)

func rq(t int64, s uint32, c *sim.Client, r sim.Route) *sim.Request {
	return &sim.Request{T: t, Session: s, Client: c, Route: r}
}

// step menjalankan satu request lewat policy seperti engine: Check lalu Observe.
func step(p sim.Policy, req *sim.Request, st sim.Status) bool {
	ch := p.Check(req)
	if ch && req.Route == sim.Hold {
		st = sim.Challenged
	}
	p.Observe(req, st)
	return ch
}

func TestFire(t *testing.T) {
	var x [features.N]float64
	x[features.SinceSeatsLog] = math.NaN()
	if m := Fire(&x); m != 0 {
		t.Fatalf("vektor bersih: mask %b", m)
	}
	cases := []struct {
		set  func(x *[features.N]float64)
		rule Rule
	}{
		{func(x *[features.N]float64) { x[features.UAScript] = 1 }, RuleUA},
		{func(x *[features.N]float64) { x[features.UAHeadless] = 1 }, RuleUA},
		{func(x *[features.N]float64) { x[features.OddHeaders] = 1 }, RuleHeaders},
		{func(x *[features.N]float64) { x[features.ASNDatacenter] = 1 }, RuleDatacenter},
		{func(x *[features.N]float64) { x[features.Req5s] = 16 }, RuleBurst},
		{func(x *[features.N]float64) { x[features.SinceSeatsLog] = math.Log1p(999) }, RuleFastSeats},
	}
	for _, c := range cases {
		y := x
		c.set(&y)
		if m := Fire(&y); m != 1<<c.rule {
			t.Errorf("%s: mask %b", c.rule, m)
		}
	}
	// Batas: req_5s = 15 dan since_seats = 1000 ms belum menyala.
	y := x
	y[features.Req5s] = 15
	y[features.SinceSeatsLog] = math.Log1p(1000)
	if m := Fire(&y); m != 0 {
		t.Errorf("batas: mask %b", m)
	}
}

func TestRules(t *testing.T) {
	r := NewRules()

	// Script bot dari datacenter: tiga rule menyala sekaligus.
	step(r, rq(-500, 1, script, sim.Event), sim.OK)
	if !step(r, rq(20, 1, script, sim.Hold), sim.OK) {
		t.Fatal("script bot harus di-challenge")
	}

	// Manusia pelan: tidak ada rule yang menyala.
	step(r, rq(-60_000, 2, human, sim.Landing), sim.OK)
	step(r, rq(-30_000, 2, human, sim.Event), sim.OK)
	step(r, rq(3_000, 2, human, sim.Seats), sim.OK)
	if step(r, rq(12_000, 2, human, sim.Hold), sim.OK) {
		t.Fatal("manusia pelan tidak boleh di-challenge")
	}

	// Hold 400 ms sesudah Seats: since_seats.
	step(r, rq(1_000, 3, human, sim.Seats), sim.OK)
	if !step(r, rq(1_400, 3, human, sim.Hold), sim.OK) {
		t.Fatal("Hold cepat sesudah Seats harus di-challenge")
	}

	// Hold tanpa Seats sama sekali: since_seats NaN, tidak menyala.
	if step(r, rq(5_000, 4, human, sim.Hold), sim.OK) {
		t.Fatal("since_seats NaN tidak boleh menyalakan rule")
	}

	// Burst: 16 asset dalam satu detik, lalu Hold jauh sesudah Seats.
	step(r, rq(2_000, 5, human, sim.Seats), sim.OK)
	for i := range 16 {
		step(r, rq(int64(4_000+i), 5, human, sim.Asset), sim.OK)
	}
	if !step(r, rq(4_500, 5, human, sim.Hold), sim.OK) {
		t.Fatal("burst harus di-challenge")
	}

	// VPN manusia: hanya rule datacenter. Setelah lulus challenge tidak di-challenge lagi.
	step(r, rq(0, 6, vpn, sim.Seats), sim.OK)
	if !step(r, rq(5_000, 6, vpn, sim.Hold), sim.OK) {
		t.Fatal("VPN harus di-challenge oleh rule datacenter")
	}
	ans := rq(13_000, 6, vpn, sim.Challenge)
	ans.Solved = true
	step(r, ans, sim.OK)
	if step(r, rq(14_000, 6, vpn, sim.Hold), sim.OK) {
		t.Fatal("session verified tidak boleh di-challenge lagi")
	}

	// Route selain Hold tidak pernah di-challenge.
	if r.Check(rq(15_000, 7, script, sim.Seats)) {
		t.Fatal("Check untuk Seats harus false")
	}

	per, total := r.Fired()
	// Script bot: Hold 20 ms sesudah Event tanpa Seats, jadi since_seats tidak ikut menyala.
	want := [NumRules]int64{RuleUA: 1, RuleHeaders: 1, RuleDatacenter: 2, RuleBurst: 1, RuleFastSeats: 1}
	if per != want || total != 4 {
		t.Fatalf("Fired = %v total %d, mau %v total 4", per, total, want)
	}
}

type fnScorer func(x *[features.N]float64) float64

func (f fnScorer) Predict(x *[features.N]float64) float64 { return f(x) }

// stubScorer: skor naik dengan req_5s, tanpa closure supaya bisa dicek tanpa alokasi.
type stubScorer struct{}

func (stubScorer) Predict(x *[features.N]float64) float64 { return x[features.Req5s] / 10 }

func TestModel(t *testing.T) {
	var got []float64
	m := NewModel(stubScorer{}, 0.5)
	m.OnScore = func(req *sim.Request, x *[features.N]float64, p float64) {
		if x[features.Req5s]/10 != p {
			t.Errorf("OnScore menerima x yang tidak cocok dengan p")
		}
		got = append(got, p)
	}

	// req_5s = 1 di Hold pertama: p = 0.1, lolos.
	if step(m, rq(0, 1, human, sim.Hold), sim.Conflict) {
		t.Fatal("p 0.1 tidak boleh di-challenge")
	}
	// Tiga request lagi dalam detik yang sama, lalu Hold: req_5s = 5, p = 0.5 >= threshold.
	for i := range 3 {
		step(m, rq(int64(100+i), 1, human, sim.Asset), sim.OK)
	}
	if !step(m, rq(200, 1, human, sim.Hold), sim.OK) {
		t.Fatal("p 0.5 harus di-challenge (>= threshold)")
	}
	// Lulus challenge, lalu Hold dengan p tinggi tetap lolos dan tidak dinilai.
	ans := rq(300, 1, human, sim.Challenge)
	ans.Solved = true
	step(m, ans, sim.OK)
	if step(m, rq(400, 1, human, sim.Hold), sim.OK) {
		t.Fatal("session verified tidak boleh di-challenge")
	}
	// Jawaban salah tidak membuat verified.
	ans2 := rq(300, 2, human, sim.Challenge)
	ans2.Solved = false
	for i := range 5 {
		step(m, rq(int64(301+i), 2, human, sim.Asset), sim.OK)
	}
	step(m, ans2, sim.OK)
	if !step(m, rq(400, 2, human, sim.Hold), sim.OK) {
		t.Fatal("jawaban salah tidak boleh membuat verified")
	}

	if len(got) != 3 || got[0] != 0.1 || got[1] != 0.5 {
		t.Fatalf("OnScore = %v", got)
	}
	if s, c := m.Counts(); s != 3 || c != 2 {
		t.Fatalf("Counts = %d, %d", s, c)
	}
	if m.Check(rq(500, 9, script, sim.Event)) {
		t.Fatal("route selain Hold harus false")
	}
}

func TestModelNoAllocs(t *testing.T) {
	m := NewModel(stubScorer{}, 0.9)
	m.Observe(rq(0, 1, human, sim.Seats), sim.OK)
	req := rq(0, 1, human, sim.Hold)
	allocs := testing.AllocsPerRun(1000, func() {
		req.T++
		m.Check(req)
	})
	if allocs != 0 {
		t.Fatalf("allocs per Check = %v", allocs)
	}
}

func TestModelThresholdWithFnScorer(t *testing.T) {
	m := NewModel(fnScorer(func(x *[features.N]float64) float64 { return x[features.UAScript] }), 1)
	if !m.Check(rq(0, 1, script, sim.Hold)) || m.Check(rq(0, 2, human, sim.Hold)) {
		t.Fatal("threshold 1 dengan skor 0/1 salah")
	}
}

func TestSnapshot(t *testing.T) {
	type row struct {
		sess uint32
		x    [features.N]float64
	}
	var rows []row
	s := NewSnapshot(func(req *sim.Request, x *[features.N]float64) {
		rows = append(rows, row{req.Session, *x})
	})
	ref := features.NewTracker()
	run := func(req *sim.Request, st sim.Status) {
		if s.Check(req) {
			t.Fatal("Snapshot tidak boleh men-challenge")
		}
		s.Observe(req, st)
		ref.Observe(req, st)
	}

	run(rq(-2_000, 1, script, sim.Event), sim.OK)
	run(rq(-1_000, 2, human, sim.Seats), sim.OK)

	var want1 [features.N]float64
	h1 := rq(10, 1, script, sim.Hold)
	ref.Vector(h1, &want1)
	run(h1, sim.Conflict)
	run(rq(40, 1, script, sim.Hold), sim.OK) // Hold kedua: tidak direkam

	var want2 [features.N]float64
	h2 := rq(3_000, 2, human, sim.Hold)
	ref.Vector(h2, &want2)
	run(h2, sim.OK)

	if len(rows) != 2 || rows[0].sess != 1 || rows[1].sess != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	same := func(a, b *[features.N]float64) bool {
		for i := range a {
			if a[i] != b[i] && !(math.IsNaN(a[i]) && math.IsNaN(b[i])) {
				return false
			}
		}
		return true
	}
	if !same(&rows[0].x, &want1) || !same(&rows[1].x, &want2) {
		t.Fatal("vektor Snapshot berbeda dari Tracker.Vector")
	}
	if rows[0].x[features.Holds] != 0 || rows[0].x[features.Pages] != 1 {
		t.Fatalf("vektor session 1: %v", rows[0].x)
	}
}

func TestSnapshotEvery(t *testing.T) {
	var holds []float64
	s := NewSnapshot(func(_ *sim.Request, x *[features.N]float64) { holds = append(holds, x[features.Holds]) })
	s.Every = true
	for i, st := range []sim.Status{sim.Conflict, sim.Conflict, sim.OK} {
		req := rq(int64(100*(i+1)), 7, script, sim.Hold)
		s.Check(req)
		s.Observe(req, st)
	}
	if len(holds) != 3 || holds[0] != 0 || holds[1] != 1 || holds[2] != 2 {
		t.Fatalf("holds = %v", holds)
	}
}

func TestHybridStrongRules(t *testing.T) {
	m := NewHybrid(fnScorer(func(*[features.N]float64) float64 { return 0 }), 0.5)
	req := rq(10, 9, script, sim.Hold)
	if !m.Check(req) {
		t.Fatal("hybrid harus men-challenge UA script walau skor model 0")
	}
	if m.ByRules() != 1 {
		t.Fatalf("ByRules = %d", m.ByRules())
	}
	s := NewStrongRules()
	if !s.Check(rq(10, 10, script, sim.Hold)) {
		t.Fatal("strong rules harus men-challenge UA script")
	}
}
