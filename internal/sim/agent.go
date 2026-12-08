package sim

import "math/rand/v2"

// actor dipanggil balik saat response sebuah main request sampai.
type actor interface {
	react(w *War, req *Request, st Status)
}

/*
agent adalah satu pelaku: satu orang, atau satu worker milik operator bot.
Bagian ini berisi hal yang sama untuk semua perilaku: random stream, Client,
session aktif, perilaku browser (asset dan beacon), dan catatan hasil.
Logika keputusan ada di flow (sekali beli) dan grabber (borong).
*/
type agent struct {
	r      *rand.Rand
	client Client
	sid    uint32
	self   actor

	label    int
	family   string
	persona  string
	operator int

	// perilaku browser
	browser    bool // memuat asset dan mengirim beacon
	noCache    bool // setiap page view memuat asset penuh
	cacheMiss  bool // cache sering terbuang: reload tetap memuat 3..9 asset
	noBeacon   bool // endpoint telemetry diblokir (ad blocker), tidak ada beacon sama sekali
	seen       uint8
	beaconOn   bool
	nextBeacon int64
	tel        telemetry
	dup        float64 // peluang main request terkirim dua kali (ketukan ganda)

	// catatan hasil
	sessions        int
	holds           int
	holdsChallenged int
	seats           int
	attempted       bool // manusia yang pernah mengirim Hold
	challenged      bool
	gaveUp          bool // menyerah di challenge
}

func (w *War) newAgent(seed int64, stream uint64, label int, family, persona string, op int) *agent {
	a := &agent{
		r:        newRand(seed, stream),
		label:    label,
		family:   family,
		persona:  persona,
		operator: op,
	}
	a.sid = w.newSession(a)
	w.agents = append(w.agents, a)
	return a
}

func isPage(r Route) bool { return r == Landing || r == Event || r == Seats }

/*
send menjadwalkan satu main request pada waktu t, lengkap dengan apa yang
dikirim browser di sekitarnya: beacon selama dwell sebelum t, asset kalau ini
page view, dan kadang ketukan ganda.
*/
func (a *agent) send(w *War, t int64, route Route, section int, solved bool) {
	a.beaconsUntil(w, t)
	req := Request{T: t, Session: a.sid, Client: &a.client, Route: route, Section: section, Solved: solved}
	w.push(req, a.self)
	if isPage(route) {
		a.pageView(w, t, route)
	}
	if a.dup > 0 && a.r.Float64() < a.dup {
		req.T = t + unif(150, 600).ms(a.r)
		w.push(req, nil)
	}
}

// pageView memuat asset (penuh kalau halaman baru atau tanpa cache) lalu
// menyalakan ulang timer beacon karena JS halaman dimuat ulang.
func (a *agent) pageView(w *War, t int64, route Route) {
	if !a.browser {
		return
	}
	bit := uint8(1) << route
	n := a.r.IntN(3)
	switch {
	case a.noCache || a.seen&bit == 0:
		n = between(a.r, 4, 9)
	case a.cacheMiss:
		n = between(a.r, 3, 9)
	}
	a.seen |= bit
	for range n {
		w.push(Request{T: t + unif(30, 400).ms(a.r), Session: a.sid, Client: &a.client, Route: Asset}, nil)
	}
	a.beaconOn = true
	a.nextBeacon = t + beaconGap(a.r)
}

func beaconGap(r *rand.Rand) int64 { return int64(between(r, 4800, 5200)) }

// beaconsUntil mengirim beacon yang jatuh selama pengguna diam di halaman, sebelum t.
func (a *agent) beaconsUntil(w *War, t int64) {
	if !a.browser || !a.beaconOn || a.noBeacon {
		return
	}
	for a.nextBeacon < t {
		req := Request{T: a.nextBeacon, Session: a.sid, Client: &a.client, Route: Beacon}
		req.Mouse, req.Keys, req.Touch = a.tel.draw(a.r)
		w.push(req, nil)
		a.nextBeacon += beaconGap(a.r)
	}
}

/*
telemetry menentukan isi beacon. Rate dalam event per detik, lalu jumlah per
beacon ditarik Poisson untuk jendela 5 detik. Kalau mouseHi diisi, Mouse per
beacon diambil uniform [mouseLo, mouseHi] (gaya bot farm dan headless).
*/
type telemetry struct {
	mouse, keys, touch float64
	mouseLo, mouseHi   int
}

func (t telemetry) draw(r *rand.Rand) (mouse, keys, touch uint16) {
	if t.mouseHi > 0 {
		mouse = uint16(between(r, t.mouseLo, t.mouseHi))
	} else {
		mouse = clamp16(poisson(r, t.mouse*5))
	}
	return mouse, clamp16(poisson(r, t.keys*5)), clamp16(poisson(r, t.touch*5))
}

// humanTel: desktop menggerakkan mouse, mobile menyentuh layar; rate per session lognormal.
func humanTel(r *rand.Rand, mobile bool) telemetry {
	if mobile {
		return telemetry{touch: logn(0.6, 0.6).draw(r)}
	}
	return telemetry{mouse: logn(8, 0.6).draw(r)}
}

// keyboardTel: pengguna keyboard saja atau assistive tech, tanpa mouse sama sekali.
func keyboardTel(*rand.Rand, bool) telemetry { return telemetry{keys: 1.5} }

// farmTel: mouse digerakkan seadanya oleh pekerja atau script, tanpa pola manusia.
func farmTel(*rand.Rand, bool) telemetry { return telemetry{mouseLo: 10, mouseHi: 80} }

// Jaringan. IP = subnet /24 << 8 | host.

func ipIn(r *rand.Rand, subnet uint32) uint32 { return subnet<<8 | uint32(between(r, 1, 254)) }

// freshSubnet mengambil /24 acak; dengan 2^24 kemungkinan, tabrakan jarang sekali.
func freshSubnet(r *rand.Rand) uint32 { return r.Uint32() >> 8 }

func pooled(r *rand.Rand, pool []uint32) uint32 { return ipIn(r, pool[r.IntN(len(pool))]) }

/*
humanNet: desktop kebanyakan di rumah (/24 sendiri), sebagian lewat VPN
(ASN datacenter, /24 dipakai bersama) atau NAT kampus/kantor. Mobile
kebanyakan di belakang CGNAT operator seluler, sisanya wifi rumah.
*/
func humanNet(w *War, r *rand.Rand, mobile bool) (uint32, ASN) {
	x := r.Float64()
	if mobile {
		if x < 0.8 {
			return pooled(r, w.cgnat), Mobile
		}
		return ipIn(r, freshSubnet(r)), Residential
	}
	switch {
	case x < 0.85:
		return ipIn(r, freshSubnet(r)), Residential
	case x < 0.89:
		return pooled(r, w.vpn), Datacenter
	default:
		return pooled(r, w.campus), Residential
	}
}

// farmNet: browser asli di balik proxy residensial (70%) atau proxy seluler (30%).
// Proxy seluler memakai HP sungguhan, jadi IP-nya ada di pool CGNAT yang sama dengan manusia.
func farmNet(w *War, r *rand.Rand, _ bool) (uint32, ASN) {
	if r.Float64() < 0.7 {
		return ipIn(r, freshSubnet(r)), Residential
	}
	return pooled(r, w.cgnat), Mobile
}

// mimicNet: device mobile lewat proxy seluler, desktop lewat proxy residensial.
func mimicNet(w *War, r *rand.Rand, mobile bool) (uint32, ASN) {
	if mobile {
		return pooled(r, w.cgnat), Mobile
	}
	return ipIn(r, freshSubnet(r)), Residential
}

var (
	desktopUAs = []UA{Chrome, Safari, Firefox}
	desktopW   = []float64{0.65, 0.20, 0.15}
	mobileUAs  = []UA{MobileSafari, ChromeAndroid}
	mobileW    = []float64{0.5, 0.5}
)

func browserUA(r *rand.Rand, mobile bool) UA {
	if mobile {
		return mobileUAs[choose(r, mobileW)]
	}
	return desktopUAs[choose(r, desktopW)]
}
