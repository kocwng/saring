package sim

import (
	"math"
	"math/rand/v2"
)

/*
persona adalah parameter satu jenis pengunjung yang ingin satu tiket lewat
browser: semua persona manusia, plus bot farm dan mimic yang memang meniru
alur manusia. Semua jeda dalam milidetik.
*/
type persona struct {
	name   string
	family string // "human" atau nama keluarga bot
	label  int
	share  float64 // porsi di antara manusia, sebelum jitter per war

	mobile   float64 // peluang device mobile
	net      func(w *War, r *rand.Rand, mobile bool) (uint32, ASN)
	tel      func(r *rand.Rand, mobile bool) telemetry
	arrive   func(r *rand.Rand) int64
	landing  bool // mulai dari Landing; kalau tidak, langsung ke halaman Event
	noCache  bool
	noBeacon bool // seluruh operator bot ini memblokir beacon
	dup      float64

	refresh  dist    // interval reload Event sebelum buka
	late     dist    // interval reload setelah lateFrom (kalau lateFrom != 0)
	lateFrom int64   // mulai kapan interval late dipakai
	periods  []int64 // auto refresh dengan periode tetap

	react, pick, retry, checkout dist
	triesLo, triesHi             int // berapa kali Conflict ditoleransi sebelum menyerah

	solve      dist    // waktu menjawab challenge
	solveP     float64 // peluang jawabannya benar
	persist    bool    // setelah gagal tetap mencoba Hold lagi (bot), bukan pergi (manusia)
	afterSolve dist    // jeda dari challenge selesai ke Hold berikutnya
}

const holdCap = 40 // batas keras Hold per actor supaya war selalu selesai

var landingDwell = logn(4000, 0.8)

// Kedatangan. Kerumunan umum: 70% sebelum buka, 30% telat sampai 3 menit.
func arriveCrowd(r *rand.Rand) int64 {
	if r.Float64() < 0.7 {
		return int64(unif(-600_000, 0).draw(r))
	}
	return int64(unif(0, 180_000).draw(r))
}

func arriveEarly(r *rand.Rand) int64 { return int64(unif(-300_000, -30_000).draw(r)) }
func arriveFarm(r *rand.Rand) int64  { return -int64(unif(5_000, 90_000).draw(r)) }

var casual = persona{
	name: "casual", family: "human", share: 0.50,
	mobile: 0.5, net: humanNet, tel: humanTel, arrive: arriveCrowd, landing: true,
	refresh: logn(30_000, 0.7), react: logn(3_000, 0.8), pick: logn(9_000, 0.6),
	retry: logn(3_000, 0.7), checkout: logn(25_000, 0.5), triesLo: 2, triesHi: 4,
	solve: logn(8_000, 0.5), solveP: 0.97, afterSolve: logn(1_200, 0.4),
}

var fanReady = func() persona {
	p := casual
	p.name, p.share, p.mobile, p.arrive = "fan_ready", 0.25, 0.2, arriveEarly
	p.refresh, p.late, p.lateFrom = logn(20_000, 0.7), logn(1_500, 0.5), -60_000
	p.react, p.pick, p.retry = logn(800, 0.5), logn(3_500, 0.6), logn(1_500, 0.6)
	p.triesLo, p.triesHi = 4, 8
	return p
}()

// autoRefresh: ekstensi browser yang me-reload halaman dengan periode tetap. Hard negative.
var autoRefresh = func() persona {
	p := fanReady
	p.name, p.share, p.mobile = "auto_refresh", 0.05, 0
	p.periods = []int64{3_000, 5_000, 10_000}
	p.react = logn(1_500, 0.5)
	return p
}()

// mobileFlaky: jaringan seluler lambat, pengguna tidak sabar dan mengetuk dua kali.
var mobileFlaky = func() persona {
	p := casual
	p.name, p.share, p.mobile, p.dup = "mobile_flaky", 0.15, 1, 0.15
	p.retry = logn(2_000, 0.7)
	return p
}()

var keyboard = func() persona {
	p := casual
	p.name, p.share, p.mobile, p.tel = "keyboard", 0.05, 0, keyboardTel
	p.pick = logn(14_000, 0.6)
	return p
}()

var humanPersonas = []*persona{&casual, &fanReady, &autoRefresh, &mobileFlaky, &keyboard}

/*
Bot farm: browser asli yang dioperasikan massal dengan solver berbayar. Ini
template; setiap operator menyalinnya lewat farmOperator dan memilih setelan
sendiri.
*/
var farm = persona{
	name: "farm", family: "farm", label: 1,
	net: farmNet, tel: farmTel, arrive: arriveFarm,
	refresh: unif(800, 2_500), react: unif(800, 2_500), pick: unif(800, 2_500),
	retry: unif(800, 2_500), checkout: unif(800, 2_500), triesLo: holdCap, triesHi: holdCap,
	solve: unif(12_000, 35_000), solveP: 0.8, persist: true, afterSolve: unif(800, 2_500),
}

/*
Bot mimic: alurnya seperti fan_ready dan mouse-nya mirip manusia. Ini
template; setiap operator menyalinnya lewat mimicOperator.
*/
var mimic = func() persona {
	p := fanReady
	p.name, p.family, p.label, p.share = "mimic", "mimic", 1, 0
	p.net, p.noCache = mimicNet, true
	p.solve, p.solveP, p.persist = farm.solve, farm.solveP, true
	return p
}()

/*
farmOperator menarik setelan satu operator farm. Semua session operator itu
berbagi setelan yang sama, jadi tidak ada satu tanda yang berlaku untuk
seluruh keluarga: separuh operator memakai jeda uniform, separuh lognormal;
separuh mulai dari Landing; separuh menggerakkan mouse ala manusia; sebagian
memblokir beacon.
*/
func farmOperator(r *rand.Rand) *persona {
	p := farm
	delay := unif(800, 2_500)
	if r.Float64() >= 0.5 {
		delay = logn(unif(1_000, 2_000).draw(r), unif(0.3, 0.7).draw(r))
	}
	p.refresh, p.react, p.pick, p.retry, p.checkout, p.afterSolve = delay, delay, delay, delay, delay, delay
	p.landing = r.Float64() < 0.5
	if r.Float64() >= 0.5 {
		p.tel = humanTel
	}
	p.noBeacon = r.Float64() < 0.2
	return &p
}

/*
mimicOperator menarik setelan satu operator mimic: separuh memakai profil
browser dengan cache (asset persis seperti manusia), timing lognormal dengan
median log-uniform [1000, 3000] ms milik operator, dan sebagian memblokir
beacon. Kedatangan dan reload jauh sebelum buka tetap seperti fan_ready.
*/
func mimicOperator(r *rand.Rand) *persona {
	p := mimic
	p.noCache = r.Float64() < 0.5
	median := math.Exp(unif(math.Log(1_000), math.Log(3_000)).draw(r))
	delay := logn(median, unif(0.4, 0.8).draw(r))
	p.late, p.react, p.pick, p.retry, p.afterSolve = delay, delay, delay, delay, delay
	p.noBeacon = r.Float64() < 0.2
	return &p
}

// flow adalah state satu actor yang mengikuti alur browser untuk satu tiket.
type flow struct {
	*agent
	p        *persona
	period   int64
	maxTries int
	tries    int
	section  int
}

func (w *War) addFlow(p *persona, stream uint64, op int) {
	a := w.newAgent(w.cfg.Seed, stream, p.label, p.family, p.name, op)
	r := a.r
	mobile := r.Float64() < p.mobile
	ip, asn := p.net(w, r, mobile)
	a.client = Client{IP: ip, ASN: asn, UA: browserUA(r, mobile), AcceptLanguage: p.label == 1 || r.Float64() < 0.99, BrowserHeaders: true}
	a.browser, a.noCache, a.dup = true, p.noCache, p.dup
	a.tel = p.tel(r, mobile)
	if p.label == 0 {
		// Ad blocker dan cache yang sering terbuang ditarik per orang, lepas dari persona.
		a.noBeacon = r.Float64() < byDevice(mobile, 0.05, 0.25)
		a.cacheMiss = r.Float64() < byDevice(mobile, 0.06, 0.03)
	} else {
		a.noBeacon = p.noBeacon
	}
	f := &flow{agent: a, p: p, maxTries: between(r, p.triesLo, p.triesHi)}
	if len(p.periods) > 0 {
		f.period = p.periods[r.IntN(len(p.periods))]
	}
	a.self = f

	t := p.arrive(r)
	if p.landing {
		a.send(w, t, Landing, 0, false)
	} else {
		a.send(w, t, Event, 0, false)
	}
}

// refreshGap adalah jeda reload Event sebelum buka, tergantung persona dan waktu.
func (f *flow) refreshGap(t int64) int64 {
	switch {
	case f.period > 0:
		return f.period + int64(between(f.r, -40, 40))
	case f.p.lateFrom != 0 && t >= f.p.lateFrom:
		return f.p.late.ms(f.r)
	}
	return f.p.refresh.ms(f.r)
}

func (f *flow) hold(w *War, t int64) {
	if f.holds >= holdCap {
		return
	}
	f.send(w, t, Hold, f.section, false)
}

func (f *flow) react(w *War, req *Request, st Status) {
	now := req.T + latency
	if st == SoldOut {
		return
	}
	p, r := f.p, f.r
	switch req.Route {
	case Landing:
		f.send(w, now+landingDwell.ms(r), Event, 0, false)
	case Event:
		if req.T < 0 {
			f.send(w, now+f.refreshGap(req.T), Event, 0, false)
		} else {
			f.send(w, now+p.react.ms(r), Seats, 0, false)
		}
	case Seats:
		// Peta kursi menunjukkan bagian yang masih ada saat halaman dimuat.
		f.section = w.pickSection(f.agent)
		f.hold(w, now+p.pick.ms(r))
	case Hold:
		switch st {
		case OK:
			f.send(w, now+p.checkout.ms(r), Checkout, 0, false)
		case Conflict:
			f.tries++
			if f.tries < f.maxTries {
				f.send(w, now+p.retry.ms(r), Seats, 0, false)
			}
		case Challenged:
			f.send(w, now+p.solve.ms(r), Challenge, 0, r.Float64() < p.solveP)
		}
	case Challenge:
		if !req.Solved && !p.persist {
			f.gaveUp = true
			return
		}
		if w.left[f.section] == 0 {
			f.section = w.pickSection(f.agent)
		}
		f.hold(w, now+p.afterSolve.ms(r))
	}
}

func byDevice(mobile bool, ifMobile, ifDesktop float64) float64 {
	if mobile {
		return ifMobile
	}
	return ifDesktop
}
