package features

import (
	"math"
	"sync"
	"testing"

	"saring/internal/sim"
)

var (
	human = &sim.Client{IP: 0x0A000105, ASN: sim.Residential, UA: sim.Chrome, AcceptLanguage: true, BrowserHeaders: true}
	bot   = &sim.Client{IP: 0xC0A80A07, ASN: sim.Datacenter, UA: sim.PythonRequests}
)

func rq(t int64, s uint32, c *sim.Client, r sim.Route) *sim.Request {
	return &sim.Request{T: t, Session: s, Client: c, Route: r}
}

func near(a, b float64) bool {
	if math.IsNaN(a) || math.IsNaN(b) {
		return math.IsNaN(a) && math.IsNaN(b)
	}
	return math.Abs(a-b) <= 1e-12*math.Max(1, math.Abs(b))
}

func check(t *testing.T, got *[N]float64, want map[int]float64) {
	t.Helper()
	for i, w := range want {
		if !near(got[i], w) {
			t.Errorf("%s = %v, mau %v", Names[i], got[i], w)
		}
	}
}

func TestNames(t *testing.T) {
	if len(Names) != N || Names[Pages] != "pages" || Names[HoldAfterOpenLog] != "hold_after_open_log" ||
		Names[Req5s] != "req_5s" || Names[SubnetSessions60s] != "subnet_sessions_60s" {
		t.Fatal("Names tidak cocok dengan index")
	}
}

// Satu session mirip manusia, semua feature dihitung manual.
func TestVectorHumanSequence(t *testing.T) {
	tr := NewTracker()
	beacon := func(T int64, m, k uint16) *sim.Request {
		r := rq(T, 1, human, sim.Beacon)
		r.Mouse, r.Keys = m, k
		return r
	}
	for _, r := range []*sim.Request{
		rq(-10000, 1, human, sim.Landing),
		rq(-9800, 1, human, sim.Asset),
		rq(-9700, 1, human, sim.Asset),
		rq(-5000, 1, human, sim.Event),
		rq(-4900, 1, human, sim.Asset),
		beacon(-2000, 30, 2),
		rq(-1900, 1, human, sim.Event),
		rq(-1800, 1, human, sim.Event), // re-tap: gap 100 ms, duplikat
		rq(500, 1, human, sim.Seats),
		rq(600, 1, human, sim.Asset),
		beacon(1200, 10, 0),
	} {
		tr.Observe(r, sim.OK)
	}

	var x [N]float64
	tr.Vector(rq(2000, 1, human, sim.Hold), &x)

	gaps := []float64{5000, 3100, 100, 2300}
	var mean float64
	for _, g := range gaps {
		mean += math.Log1p(g)
	}
	mean /= 4
	var ss float64
	for _, g := range gaps {
		d := math.Log1p(g) - mean
		ss += d * d
	}
	check(t, &x, map[int]float64{
		Pages:             5,
		AssetsPerPage:     4.0 / 5,
		BeaconsPerS:       2.0 / 13,
		MousePerS:         40.0 / 13,
		KeysPerS:          2.0 / 13,
		TouchPerS:         0,
		GapMinLog:         math.Log1p(100),
		GapLogMean:        mean,
		GapLogStd:         math.Sqrt(ss / 3),
		FastGapFrac:       0.25,
		DurationS:         12,
		FirstSeenS:        -10,
		SinceSeatsLog:     math.Log1p(1500),
		SeatsViews:        1,
		Holds:             0,
		Conflicts:         0,
		DupFrac:           1.0 / 5,
		Req5s:             7, // detik [-2, 2]: T -2000, -1900, -1800, 500, 600, 1200, ditambah request ini
		ASNDatacenter:     0,
		ASNMobile:         0,
		UAScript:          0,
		UAHeadless:        0,
		NoAcceptLanguage:  0,
		OddHeaders:        0,
		SubnetSessions60s: 1,
		HoldAfterOpenLog:  math.Log1p(2000),
	})
}

// Session yang belum pernah terlihat: tanpa riwayat, request ini yang pertama.
func TestVectorUnknownSession(t *testing.T) {
	tr := NewTracker()
	var x [N]float64
	for i := range x {
		x[i] = 42 // pastikan semua slot ditimpa
	}
	tr.Vector(rq(-3000, 9, bot, sim.Hold), &x)
	nan := math.NaN()
	check(t, &x, map[int]float64{
		Pages: 0, AssetsPerPage: 0, BeaconsPerS: 0, MousePerS: 0, KeysPerS: 0, TouchPerS: 0,
		GapMinLog: nan, GapLogMean: nan, GapLogStd: nan, FastGapFrac: nan,
		DurationS: 0, FirstSeenS: -3, SinceSeatsLog: nan, SeatsViews: 0, Holds: 0, Conflicts: 0,
		DupFrac: nan, Req5s: 1, ASNDatacenter: 1, ASNMobile: 0, UAScript: 1, UAHeadless: 0,
		NoAcceptLanguage: 1, OddHeaders: 1, SubnetSessions60s: 1, HoldAfterOpenLog: 0,
	})
}

// Satu gap: std masih NaN, min/mean/fast sudah terisi.
func TestVectorOneGap(t *testing.T) {
	tr := NewTracker()
	tr.Observe(rq(-400, 2, bot, sim.Event), sim.OK)
	tr.Observe(rq(-250, 2, bot, sim.Event), sim.OK)
	var x [N]float64
	tr.Vector(rq(10, 2, bot, sim.Hold), &x)
	check(t, &x, map[int]float64{
		Pages: 2, GapMinLog: math.Log1p(150), GapLogMean: math.Log1p(150), GapLogStd: math.NaN(),
		FastGapFrac: 1, DupFrac: 0.5, SinceSeatsLog: math.NaN(), DurationS: 0.41, FirstSeenS: -0.4,
		AssetsPerPage: 0, Req5s: 3, HoldAfterOpenLog: math.Log1p(10),
	})
}

func TestHoldsConflictsAndClientFlags(t *testing.T) {
	tr := NewTracker()
	c := &sim.Client{IP: 0x01020304, ASN: sim.Mobile, UA: sim.HeadlessChrome, AcceptLanguage: true}
	tr.Observe(rq(0, 3, c, sim.Seats), sim.OK)
	tr.Observe(rq(300, 3, c, sim.Hold), sim.Conflict)
	tr.Observe(rq(600, 3, c, sim.Hold), sim.Challenged)
	tr.Observe(rq(900, 3, c, sim.Seats), sim.OK)
	var x [N]float64
	tr.Vector(rq(1400, 3, c, sim.Hold), &x)
	check(t, &x, map[int]float64{
		Holds: 2, Conflicts: 1, SeatsViews: 2, SinceSeatsLog: math.Log1p(500),
		DupFrac:       1.0 / 4, // Hold kedua mengulang Hold dalam 300 ms
		ASNDatacenter: 0, ASNMobile: 1, UAScript: 0, UAHeadless: 1, NoAcceptLanguage: 0, OddHeaders: 1,
		AssetsPerPage: 0, Req5s: 5,
	})
}

// req_5s memakai ring per detik: hanya detik [cur-4, cur] yang dihitung.
func TestReq5sWindow(t *testing.T) {
	tr := NewTracker()
	for i := range 20 {
		tr.Observe(rq(int64(10_000+i*10), 4, bot, sim.Asset), sim.OK)
	}
	var x [N]float64
	tr.Vector(rq(10_999, 4, bot, sim.Hold), &x)
	check(t, &x, map[int]float64{Req5s: 21})
	tr.Vector(rq(14_999, 4, bot, sim.Hold), &x)
	check(t, &x, map[int]float64{Req5s: 21})
	tr.Vector(rq(15_000, 4, bot, sim.Hold), &x)
	check(t, &x, map[int]float64{Req5s: 1})

	// Request telat dari detik yang slot-nya sudah dipakai detik lebih baru diabaikan.
	tr.Observe(rq(15_100, 4, bot, sim.Asset), sim.OK) // detik 15 menimpa slot detik 10
	tr.Observe(rq(10_500, 4, bot, sim.Asset), sim.OK)
	tr.Vector(rq(15_200, 4, bot, sim.Hold), &x)
	check(t, &x, map[int]float64{Req5s: 2})
}

// Gap negatif (request datang tidak berurutan) dijepit ke 0.
func TestOutOfOrderGap(t *testing.T) {
	tr := NewTracker()
	tr.Observe(rq(1000, 5, bot, sim.Event), sim.OK)
	tr.Observe(rq(900, 5, bot, sim.Seats), sim.OK)
	var x [N]float64
	tr.Vector(rq(1000, 5, bot, sim.Hold), &x)
	check(t, &x, map[int]float64{GapMinLog: 0, FastGapFrac: 1, DurationS: 0, SinceSeatsLog: math.Log1p(100)})
}

func TestVerified(t *testing.T) {
	tr := NewTracker()
	ch := func(T int64, s uint32, solved bool) *sim.Request {
		r := rq(T, s, human, sim.Challenge)
		r.Solved = solved
		return r
	}
	tr.Observe(ch(0, 1, true), sim.OK)
	tr.Observe(ch(0, 2, false), sim.OK)
	tr.Observe(ch(0, 3, true), sim.Challenged)
	if !tr.Verified(rq(100, 1, human, sim.Hold)) {
		t.Error("session 1 harusnya verified")
	}
	if tr.Verified(rq(100, 2, human, sim.Hold)) || tr.Verified(rq(100, 3, human, sim.Hold)) || tr.Verified(rq(100, 4, human, sim.Hold)) {
		t.Error("session 2, 3, 4 tidak boleh verified")
	}
	if tr.Verified(rq(IdleTTL+1, 1, human, sim.Hold)) {
		t.Error("verified harus hilang sesudah idle > IdleTTL")
	}
}

func TestEviction(t *testing.T) {
	tr := NewTracker()
	for s := uint32(1); s <= 1000; s++ {
		tr.Observe(rq(0, s, human, sim.Landing), sim.OK)
	}
	if tr.Len() != 1000 {
		t.Fatalf("Len = %d", tr.Len())
	}

	// Belum tersapu tapi sudah idle: Vector memperlakukannya sebagai baru.
	var x [N]float64
	tr.Vector(rq(IdleTTL+1, 7, human, sim.Hold), &x)
	check(t, &x, map[int]float64{Pages: 0, FirstSeenS: float64(IdleTTL+1) / 1000, DurationS: 0})
	// Masih tepat di batas: belum dianggap idle.
	tr.Vector(rq(IdleTTL, 7, human, sim.Hold), &x)
	check(t, &x, map[int]float64{Pages: 1, FirstSeenS: 0})

	// Session yang kembali sesudah idle mulai dari nol.
	tr.Observe(rq(IdleTTL+5, 7, human, sim.Event), sim.OK)
	tr.Vector(rq(IdleTTL+10, 7, human, sim.Hold), &x)
	check(t, &x, map[int]float64{Pages: 1, FirstSeenS: float64(IdleTTL+5) / 1000, GapMinLog: math.NaN()})

	// Request baru di semua shard memicu sweep: session lama hilang.
	for s := uint32(2001); s <= 3000; s++ {
		tr.Observe(rq(IdleTTL+SweepEvery+1, s, human, sim.Landing), sim.OK)
	}
	if got := tr.Len(); got != 1001 { // 1000 baru + session 7 yang masih aktif
		t.Fatalf("Len sesudah sweep = %d, mau 1001", got)
	}
}

func TestSubnetSessions(t *testing.T) {
	tr := NewTracker()
	a := &sim.Client{IP: 0x0B0C0D01, ASN: sim.Mobile, UA: sim.MobileSafari, AcceptLanguage: true, BrowserHeaders: true}
	b := &sim.Client{IP: 0x0B0C0DFE, ASN: sim.Mobile, UA: sim.ChromeAndroid, AcceptLanguage: true, BrowserHeaders: true}
	other := &sim.Client{IP: 0x0B0C0E01, ASN: sim.Mobile, UA: sim.ChromeAndroid, AcceptLanguage: true, BrowserHeaders: true}

	tr.Observe(rq(0, 1, a, sim.Landing), sim.OK)
	tr.Observe(rq(1000, 1, a, sim.Event), sim.OK) // session sama, tidak dihitung lagi
	tr.Observe(rq(10_000, 2, b, sim.Landing), sim.OK)
	tr.Observe(rq(20_000, 9, other, sim.Landing), sim.OK) // /24 lain
	tr.Observe(rq(35_000, 3, a, sim.Landing), sim.OK)     // bucket berikutnya

	var x [N]float64
	cases := []struct {
		T    int64
		sess uint32
		want float64
	}{
		{29_999, 2, 2}, // bucket 0: session 1, 2
		{40_000, 3, 3}, // bucket 1 + bucket 0
		{65_000, 3, 1}, // bucket 2: hanya bucket 1 (session 3)
		{95_000, 3, 0}, // bucket 3: kosong
		{40_000, 4, 4}, // session baru ikut dihitung
	}
	for _, c := range cases {
		tr.Vector(rq(c.T, c.sess, a, sim.Hold), &x)
		if x[SubnetSessions60s] != c.want {
			t.Errorf("T=%d session=%d: subnet_sessions_60s = %v, mau %v", c.T, c.sess, x[SubnetSessions60s], c.want)
		}
	}
	tr.Vector(rq(25_000, 9, other, sim.Hold), &x)
	if x[SubnetSessions60s] != 1 {
		t.Errorf("subnet lain = %v, mau 1", x[SubnetSessions60s])
	}

	// Counter subnet yang sudah lewat dua bucket ikut tersapu.
	tr.Observe(rq(200_000, 50, &sim.Client{IP: 0x7F000001}, sim.Landing), sim.OK)
	tr.Observe(rq(200_001, 51, &sim.Client{IP: 0x7F000002}, sim.Landing), sim.OK)
	if n := tr.SubnetLen(); n < 1 || n > 3 {
		t.Errorf("SubnetLen = %d", n)
	}
}

func TestNoAllocs(t *testing.T) {
	tr := NewTracker()
	tr.Observe(rq(0, 1, human, sim.Landing), sim.OK)
	var x [N]float64
	T := int64(0)
	allocs := testing.AllocsPerRun(1000, func() {
		T += 7
		tr.Observe(rq(T, 1, human, sim.Beacon), sim.OK)
		tr.Vector(rq(T, 1, human, sim.Hold), &x)
		_ = tr.Verified(rq(T, 1, human, sim.Hold))
	})
	if allocs != 0 {
		t.Fatalf("allocs per run = %v, mau 0", allocs)
	}
}

func TestConcurrent(t *testing.T) {
	tr := NewTracker()
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			var x [N]float64
			for i := range 2000 {
				s := uint32(g*100 + i%100)
				T := int64(i * 50)
				tr.Observe(rq(T, s, human, sim.Route(i%8)), sim.OK)
				tr.Vector(rq(T+1, s, human, sim.Hold), &x)
			}
		})
	}
	wg.Wait()
	if tr.Len() != 800 {
		t.Fatalf("Len = %d, mau 800", tr.Len())
	}
}

func benchReqs(n int) []sim.Request {
	clients := make([]sim.Client, 256)
	for i := range clients {
		clients[i] = sim.Client{IP: uint32(i) << 8, UA: sim.Chrome, AcceptLanguage: true, BrowserHeaders: true}
	}
	reqs := make([]sim.Request, n)
	for i := range reqs {
		reqs[i] = sim.Request{Session: uint32(i), Client: &clients[i%len(clients)], Route: sim.Beacon, Mouse: 5}
	}
	return reqs
}

func BenchmarkObserveVector(b *testing.B) {
	tr := NewTracker()
	reqs := benchReqs(20_000)
	var x [N]float64
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		r := &reqs[i%len(reqs)]
		r.T = int64(i)
		r.Route = sim.Route(i % 8)
		tr.Observe(r, sim.OK)
		r.Route = sim.Hold
		tr.Vector(r, &x)
		i++
	}
}

func BenchmarkObserveVectorParallel(b *testing.B) {
	tr := NewTracker()
	const perG = 4096
	var mu sync.Mutex
	next := 0
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		mu.Lock()
		base := next
		next += perG
		mu.Unlock()
		reqs := benchReqs(perG)
		for j := range reqs {
			reqs[j].Session = uint32(base + j)
		}
		var x [N]float64
		i := 0
		for pb.Next() {
			r := &reqs[i%perG]
			r.T = int64(i)
			r.Route = sim.Route(i % 8)
			tr.Observe(r, sim.OK)
			r.Route = sim.Hold
			tr.Vector(r, &x)
			i++
		}
	})
}
