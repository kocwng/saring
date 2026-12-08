package sim

import (
	"encoding/binary"
	"hash/fnv"
	"reflect"
	"testing"
	"time"
)

// streamHash menjalankan war dan meng-hash seluruh request beserta statusnya.
func streamHash(t *testing.T, cfg Config, p Policy) (Outcome, uint64) {
	t.Helper()
	w := New(cfg)
	h := fnv.New64a()
	var buf [40]byte
	w.Trace = func(r *Request, st Status) {
		binary.LittleEndian.PutUint64(buf[0:], uint64(r.T))
		binary.LittleEndian.PutUint32(buf[8:], r.Session)
		binary.LittleEndian.PutUint32(buf[12:], r.Client.IP)
		buf[16], buf[17], buf[18] = byte(r.Route), byte(st), byte(r.Client.UA)
		binary.LittleEndian.PutUint16(buf[19:], r.Mouse)
		binary.LittleEndian.PutUint16(buf[21:], r.Keys)
		binary.LittleEndian.PutUint16(buf[23:], r.Touch)
		binary.LittleEndian.PutUint32(buf[25:], uint32(r.Section))
		buf[29] = 0
		if r.Solved {
			buf[29] = 1
		}
		h.Write(buf[:30])
	}
	return w.Run(p), h.Sum64()
}

func TestDeterministic(t *testing.T) {
	cfg := DefaultConfig(7)
	cfg.HumanScale = 0.3
	o1, h1 := streamHash(t, cfg, Allow{})
	o2, h2 := streamHash(t, cfg, Allow{})
	if h1 != h2 || !reflect.DeepEqual(o1, o2) {
		t.Fatalf("seed sama, hasil beda: %x vs %x", h1, h2)
	}

	// Run kedua pada War yang sama juga harus identik.
	w := New(cfg)
	a, b := w.Run(Allow{}), w.Run(Allow{})
	if !reflect.DeepEqual(a, b) || !reflect.DeepEqual(a, o1) {
		t.Fatal("Run ulang pada War yang sama tidak identik")
	}

	cfg.Seed = 8
	o3, h3 := streamHash(t, cfg, Allow{})
	if h3 == h1 || reflect.DeepEqual(o1, o3) {
		t.Fatal("seed berbeda menghasilkan war yang sama")
	}
}

// orderPolicy memeriksa bahwa request sampai ke policy dalam urutan waktu.
type orderPolicy struct {
	last int64
	bad  int
}

func (p *orderPolicy) Check(r *Request) bool {
	if r.T < p.last {
		p.bad++
	}
	p.last = r.T
	return false
}
func (p *orderPolicy) Observe(*Request, Status) {}

func TestOrderAndSideStatus(t *testing.T) {
	cfg := DefaultConfig(3)
	cfg.HumanScale = 0.2
	w := New(cfg)
	w.Trace = func(r *Request, st Status) {
		if !r.Route.Main() && st != OK {
			t.Fatalf("%v dijawab %v", r.Route, st)
		}
	}
	p := &orderPolicy{last: -1 << 62}
	w.Run(p)
	if p.bad > 0 {
		t.Fatalf("%d request keluar dari urutan waktu", p.bad)
	}
}

// Asset dan Beacon di queue tidak pernah membawa actor, jadi tidak pernah memanggil balik.
func TestSidePushHasNoActor(t *testing.T) {
	cfg := DefaultConfig(4)
	cfg.HumanScale = 0.1
	w := New(cfg)
	bad := 0
	check := func() {
		for _, ev := range w.q {
			if !ev.req.Route.Main() && ev.who != nil {
				bad++
			}
		}
	}
	steps := 0
	w.Trace = func(*Request, Status) {
		steps++
		if steps%5000 == 0 {
			check()
		}
	}
	w.Run(Allow{})
	if bad > 0 {
		t.Fatalf("%d request sampingan punya callback", bad)
	}
}

func logShares(t *testing.T, o Outcome) {
	t.Helper()
	sold := o.Stock - o.SeatsUnsold
	pct := func(n int) float64 { return 100 * float64(n) / float64(max(sold, 1)) }
	t.Logf("seed %d: requests %d, sold out %v at %d ms, humans %.1f%% (%d)", o.Seed, o.Requests, o.SoldOut, o.SoldOutMs, pct(o.SeatsHuman), o.SeatsHuman)
	for _, f := range botFamilies {
		fs := o.Families[f]
		t.Logf("  %-8s %5.1f%% (%d seats, %d ops, %d sessions)", f, pct(fs.Seats), fs.Seats, fs.Operators, fs.Sessions)
	}
}

func TestAllowBotsTakeSeats(t *testing.T) {
	for seed := int64(1); seed <= 3; seed++ {
		start := time.Now()
		o := New(DefaultConfig(seed)).Run(Allow{})
		t.Logf("wall %v", time.Since(start))
		logShares(t, o)
		if o.SeatsBot == 0 || o.SeatsHuman == 0 {
			t.Fatalf("seed %d: bot %d, human %d", seed, o.SeatsBot, o.SeatsHuman)
		}
		if o.SeatsHuman+o.SeatsBot+o.SeatsUnsold != o.Stock {
			t.Fatal("kursi tidak seimbang")
		}
		if o.HumansGotSeat != o.SeatsHuman {
			t.Fatal("manusia mendapat lebih dari satu kursi")
		}
	}
}

func TestNoBots(t *testing.T) {
	cfg := DefaultConfig(5)
	cfg.BotScale = 0
	o := New(cfg).Run(Allow{})
	if o.SeatsBot != 0 || o.BotSessions != 0 || o.SeatsHuman != o.Stock {
		t.Fatalf("tanpa bot: human %d bot %d stock %d", o.SeatsHuman, o.SeatsBot, o.Stock)
	}
}

// cheatPolicy men-challenge setiap Hold bot yang belum terverifikasi, memakai label asli.
type cheatPolicy struct {
	w        *War
	verified map[uint32]bool
}

func (p *cheatPolicy) Check(r *Request) bool {
	return r.Route == Hold && !p.verified[r.Session] && p.w.Info(r.Session).Label == 1
}

func (p *cheatPolicy) Observe(r *Request, st Status) {
	if r.Route == Challenge && r.Solved {
		p.verified[r.Session] = true
	}
}

func TestChallengeBots(t *testing.T) {
	// Manusia dikurangi supaya stok bertahan lebih lama dari waktu solver.
	cfg := DefaultConfig(2)
	cfg.HumanScale = 0.1
	w := New(cfg)
	o := w.Run(&cheatPolicy{w: w, verified: map[uint32]bool{}})
	logShares(t, o)
	if s := o.Families["script"].Seats + o.Families["headless"].Seats; s != 0 {
		t.Fatalf("script/headless masih dapat %d kursi", s)
	}
	if o.Families["farm"].Seats+o.Families["mimic"].Seats == 0 {
		t.Fatal("farm/mimic seharusnya bisa lolos lewat solver")
	}
	if o.HumanSessionsChallenged != 0 || o.BotSessionsChallenged == 0 {
		t.Fatalf("challenge salah sasaran: human %d bot %d", o.HumanSessionsChallenged, o.BotSessionsChallenged)
	}
	t.Logf("bot sessions challenged %d, holds challenged %d", o.BotSessionsChallenged, o.HoldsChallenged)
}

func TestInfo(t *testing.T) {
	w := New(DefaultConfig(1))
	seen := map[string]int{}
	for i := range w.sess {
		id := uint32(i+1) * idMul
		info := w.Info(id)
		if info.Label < 0 {
			t.Fatal("session terdaftar tidak dikenal")
		}
		seen[info.Family]++
	}
	for _, f := range append([]string{"human"}, botFamilies...) {
		if seen[f] == 0 {
			t.Fatalf("keluarga %s kosong", f)
		}
	}
	if w.Info(0).Label != -1 {
		t.Fatal("id 0 seharusnya tidak dikenal")
	}
}

func BenchmarkWar(b *testing.B) {
	for b.Loop() {
		o := New(DefaultConfig(1)).Run(Allow{})
		b.ReportMetric(float64(o.Requests), "req/war")
	}
}

// TestHeterogeneity memeriksa bahwa setiap tanda mudah di v1 kini hanya berlaku untuk sebagian actor.
func TestHeterogeneity(t *testing.T) {
	w := New(DefaultConfig(1))
	beacons := map[uint32]int{}
	w.Trace = func(r *Request, _ Status) {
		if r.Route == Beacon {
			beacons[r.Session]++
		}
	}
	o := w.Run(Allow{})

	var humans, blocked, miss int
	type pair struct{ yes, no int }
	farmLanding, farmUniform, mimicCache, headlessJitter := pair{}, pair{}, pair{}, pair{}
	count := func(p *pair, b bool) {
		if b {
			p.yes++
		} else {
			p.no++
		}
	}
	for _, a := range w.agents {
		if a.noBeacon && beacons[a.sid] > 0 {
			t.Fatalf("%s/%s memblokir beacon tapi mengirim %d", a.family, a.persona, beacons[a.sid])
		}
		switch a.family {
		case "human":
			humans++
			if a.noBeacon {
				blocked++
			}
			if a.cacheMiss {
				miss++
			}
		case "farm":
			p := a.self.(*flow).p
			count(&farmLanding, p.landing)
			count(&farmUniform, !p.react.log)
		case "mimic":
			count(&mimicCache, !a.self.(*flow).p.noCache)
		case "headless":
			count(&headlessJitter, a.self.(*grabber).jitter)
		}
	}
	t.Logf("humans %d: ad block %.1f%%, cache miss %.1f%%", humans, 100*float64(blocked)/float64(humans), 100*float64(miss)/float64(humans))
	t.Logf("farm sessions landing %v, uniform delay %v; mimic cache %v; headless jitter %v", farmLanding, farmUniform, mimicCache, headlessJitter)
	if blocked == 0 || miss == 0 {
		t.Fatal("tidak ada manusia dengan ad block atau cache miss")
	}
	for _, p := range []pair{farmLanding, farmUniform, mimicCache} {
		if p.yes == 0 || p.no == 0 {
			t.Fatal("setelan operator tidak bervariasi")
		}
	}

	ff, mf := o.Families["farm"], o.Families["mimic"]
	if ff.Operators < 20 || ff.Operators > 40 || mf.Operators < 10 || mf.Operators > 20 {
		t.Fatalf("jumlah operator: farm %d, mimic %d", ff.Operators, mf.Operators)
	}
	if ff.Sessions <= ff.Operators || mf.Sessions <= mf.Operators {
		t.Fatal("session farm/mimic tidak dikelompokkan ke operator")
	}
}

func TestHeadlessJitterVaries(t *testing.T) {
	var on, off int
	for seed := int64(1); seed <= 3; seed++ {
		for _, a := range New(DefaultConfig(seed)).agents {
			if g, ok := a.self.(*grabber); ok && a.family == "headless" {
				if g.jitter {
					on++
				} else {
					off++
				}
			}
		}
	}
	if on == 0 || off == 0 {
		t.Fatalf("headless jitter tidak bervariasi: %d/%d", on, off)
	}
}

/*
TestColdHolds: sebagian session bot mengirim Hold tanpa pernah memuat Seats,
dan sebagian session (cookie baru operator cold) bahkan memulai dengan Hold.
Manusia, farm, dan mimic selalu melihat Seats dulu.
*/
func TestColdHolds(t *testing.T) {
	for seed := int64(1); seed <= 3; seed++ {
		w := New(DefaultConfig(seed))
		first := map[uint32]Route{}
		seats := map[uint32]bool{}
		holdNoSeats := map[uint32]bool{} // session -> Hold pertamanya tanpa Seats
		w.Trace = func(r *Request, _ Status) {
			if _, ok := first[r.Session]; !ok {
				first[r.Session] = r.Route
			}
			switch r.Route {
			case Seats:
				seats[r.Session] = true
			case Hold:
				if _, ok := holdNoSeats[r.Session]; !ok {
					holdNoSeats[r.Session] = !seats[r.Session]
				}
			}
		}
		o := w.Run(Allow{})

		var botHold, botCold, botFirstHold int
		perFam := map[string][2]int{}
		for s, cold := range holdNoSeats {
			info := w.Info(s)
			if info.Label == 0 || info.Family == "farm" || info.Family == "mimic" {
				if cold {
					t.Fatalf("%s session Hold tanpa Seats", info.Persona)
				}
				continue
			}
			c := perFam[info.Family]
			c[0]++
			botHold++
			if cold {
				c[1]++
				botCold++
			}
			perFam[info.Family] = c
			if first[s] == Hold {
				botFirstHold++
			}
		}
		var allBotHold int
		for s := range holdNoSeats {
			if w.Info(s).Label == 1 {
				allBotHold++
			}
		}
		var coldOps, skipOps int
		for _, a := range w.agents {
			if g, ok := a.self.(*grabber); ok {
				if g.cold {
					coldOps++
				}
				if g.skipSeats && a.family == "headless" {
					skipOps++
				}
			}
		}
		logShares(t, o)
		t.Logf("  bot Hold sessions tanpa Seats: %d/%d (%.1f%% dari semua session bot yang Hold); Hold sebagai request pertama: %d; script %v, headless %v; worker cold %d, headless skip %d",
			botCold, allBotHold, 100*float64(botCold)/float64(allBotHold), botFirstHold, perFam["script"], perFam["headless"], coldOps, skipOps)
		if coldOps == 0 || botCold == 0 || botFirstHold == 0 {
			t.Fatalf("seed %d: tidak ada cold Hold (worker %d, sessions %d, first %d)", seed, coldOps, botCold, botFirstHold)
		}
	}
}
