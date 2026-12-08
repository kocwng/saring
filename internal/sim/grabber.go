package sim

import (
	"math"
	"math/rand/v2"
)

/*
grabKind adalah parameter bot borongan (script dan headless): satu operator
ingin beberapa tiket, mengulang Event -> Seats -> Hold secepat mungkin, dan
mengganti cookie (rotasi session) supaya batas per session ter-reset.
Sebagian operator melewati Seats sama sekali dan langsung POST Hold karena
id bagian sudah diketahui dari penjualan sebelumnya atau dari source halaman.
*/
type grabKind struct {
	name        string
	arrive      dist // berapa ms sebelum buka mulai polling
	poll        dist // interval reload Event sebelum buka, juga jeda antar putaran
	toSeats     dist
	toHold      dist
	conflict    dist // jeda setelah Conflict atau challenge
	checkout    dist
	rotateP     float64 // peluang rotasi session setelah checkout
	reloadSeats bool    // Conflict -> muat ulang Seats (headless) atau langsung Hold bagian berikutnya (script)
	front       bool    // pilih bagian terdepan yang masih ada; kalau tidak, acak di bagian 0..2
}

const (
	grabHoldCap = 30 // batas Hold per operator
	stuckAfter  = 3  // Conflict beruntun pada session yang sudah memegang kursi sebelum rotasi
)

var scriptKind = grabKind{
	name: "script", arrive: unif(2_000, 8_000), poll: unif(150, 400),
	toSeats: unif(5, 40), toHold: unif(5, 40), conflict: unif(10, 60), checkout: unif(50, 200),
	rotateP: 0.7,
}

var headlessKind = grabKind{
	name: "headless", arrive: unif(10_000, 60_000), poll: unif(450, 550),
	toSeats: unif(250, 350), toHold: unif(250, 350), conflict: unif(250, 350), checkout: unif(400, 600),
	rotateP: 0.5, reloadSeats: true, front: true,
}

// operator adalah pemilik bot; worker-nya berbagi target tiket dan kuota Hold.
type operator struct {
	goal, got, holds int
}

// grabOpts adalah setelan yang ditarik sekali per operator.
type grabOpts struct {
	jitter    bool // mengacak jeda supaya tidak terlihat periodik
	skipSeats bool // tidak pernah memuat Seats: Hold langsung setelah Event
	cold      bool // cookie baru hasil rotasi langsung POST Hold sebagai request pertama
}

type grabber struct {
	*agent
	grabOpts
	k       *grabKind
	op      *operator
	section int
	held    bool // session ini sudah memegang kursi
	streak  int  // Conflict beruntun
}

var jitterFactor = logn(1, 0.3)

// wait menarik satu jeda; operator dengan jitter mengalikannya dengan faktor lognormal bermedian 1.
func (g *grabber) wait(d dist) int64 {
	v := d.draw(g.r)
	if g.jitter {
		v *= jitterFactor.draw(g.r)
	}
	return max(1, int64(math.Round(v)))
}

func (w *War) addGrabber(k *grabKind, op *operator, opID int, stream uint64, client Client, browser bool, tel telemetry, opts grabOpts) {
	a := w.newAgent(w.cfg.Seed, stream, 1, k.name, k.name, opID)
	a.client = client
	a.browser, a.noCache, a.tel = browser, true, tel
	g := &grabber{agent: a, grabOpts: opts, k: k, op: op}
	a.self = g
	a.send(w, -k.arrive.ms(a.r), Event, 0, false)
}

func (g *grabber) hold(w *War, t int64) {
	if g.op.holds >= grabHoldCap {
		return
	}
	g.op.holds++
	g.send(w, t, Hold, g.section, false)
}

/*
restart memulai putaran baru dari halaman Event, opsional dengan cookie baru.
Operator cold tidak repot: cookie baru langsung POST Hold ke bagian terakhir
yang diincar.
*/
func (g *grabber) restart(w *War, t int64, rotate bool) {
	if rotate {
		w.rotate(g.agent)
		g.held, g.streak = false, 0
		if g.cold {
			g.hold(w, t)
			return
		}
	}
	g.send(w, t, Event, 0, false)
}

// guessSection: tanpa melihat peta kursi, bot mengincar salah satu bagian depan.
func (g *grabber) guessSection(w *War) int { return min(g.r.IntN(3), len(w.left)-1) }

func (g *grabber) react(w *War, req *Request, st Status) {
	if st == SoldOut || g.op.got >= g.op.goal {
		return
	}
	now := req.T + latency
	k, r := g.k, g.r
	switch req.Route {
	case Event:
		if req.T < 0 {
			g.send(w, now+g.wait(k.poll), Event, 0, false)
		} else if g.skipSeats {
			g.section = g.guessSection(w)
			g.hold(w, now+g.wait(k.toHold))
		} else {
			g.send(w, now+g.wait(k.toSeats), Seats, 0, false)
		}
	case Seats:
		if k.front {
			g.section = w.remainingFront()
		} else {
			g.section = g.guessSection(w)
		}
		g.hold(w, now+g.wait(k.toHold))
	case Hold:
		switch st {
		case OK:
			g.held, g.streak = true, 0
			g.send(w, now+g.wait(k.checkout), Checkout, 0, false)
		case Conflict:
			g.streak++
			switch {
			case g.held && g.streak >= stuckAfter:
				g.restart(w, now+g.wait(k.conflict), true)
			case k.reloadSeats && !g.skipSeats:
				g.send(w, now+g.wait(k.conflict), Seats, 0, false)
			default:
				g.section = (g.section + 1) % len(w.left)
				g.hold(w, now+g.wait(k.conflict))
			}
		case Challenged:
			// Tidak bisa menjawab challenge: buang cookie, coba lagi sebagai session baru.
			g.restart(w, now+g.wait(k.conflict), true)
		}
	case Checkout:
		g.op.got++
		if g.op.got < g.op.goal {
			g.restart(w, now+g.wait(k.poll), r.Float64() < k.rotateP)
		}
	}
}

// Header dan User-Agent bot script: library HTTP atau Chrome palsu.
var (
	scriptUAs = []UA{PythonRequests, Curl, GoHTTP, Chrome}
	scriptW   = []float64{0.4, 0.1, 0.1, 0.4}
)

/*
addScriptOperator: operator memiliki 1..3 /24 (datacenter, atau proxy
residensial), satu worker per /24, semua berbagi target dan kuota. 40%
operator "cold": tidak pernah memuat Seats, dan cookie baru langsung POST Hold.
*/
func (w *War) addScriptOperator(rb *rand.Rand, opID int, stream uint64, cold bool) int {
	op := &operator{goal: between(rb, 4, 10)}
	workers := between(rb, 1, 3)
	asn := Residential
	if rb.Float64() < 0.8 {
		asn = Datacenter
	}
	ua := scriptUAs[choose(rb, scriptW)]
	lang := rb.Float64() < 0.3
	opts := grabOpts{skipSeats: cold, cold: cold}
	for i := range workers {
		ip := ipIn(rb, freshSubnet(rb))
		client := Client{IP: ip, ASN: asn, UA: ua, AcceptLanguage: lang, BrowserHeaders: false}
		w.addGrabber(&scriptKind, op, opID, stream+uint64(i), client, false, telemetry{}, opts)
	}
	return workers
}

/*
addHeadlessOperator: satu Chrome terotomasi, header lengkap, tanpa cache,
mouse nyaris diam. 30% operator mengacak jedanya, dan 30% memanggil API Hold
dari konteks halaman tanpa memuat Seats.
*/
func (w *War) addHeadlessOperator(rb *rand.Rand, opID int, stream uint64, skipSeats bool) {
	op := &operator{goal: between(rb, 2, 6)}
	asn := Residential
	if rb.Float64() < 0.5 {
		asn = Datacenter
	}
	ua := Chrome
	if rb.Float64() < 0.25 {
		ua = HeadlessChrome
	}
	tel := telemetry{}
	if rb.Float64() >= 0.6 {
		tel = telemetry{mouseLo: 3, mouseHi: 12}
	}
	opts := grabOpts{jitter: rb.Float64() < 0.3, skipSeats: skipSeats}
	client := Client{IP: ipIn(rb, freshSubnet(rb)), ASN: asn, UA: ua, AcceptLanguage: true, BrowserHeaders: true}
	w.addGrabber(&headlessKind, op, opID, stream, client, true, tel, opts)
}
