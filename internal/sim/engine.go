package sim

// latency adalah jeda dari request sampai response diterima client, dalam ms.
const latency = 20

// Config adalah parameter satu war. Pakai DefaultConfig lalu ubah yang perlu.
type Config struct {
	Seed       int64
	Stock      int     // jumlah kursi; 0 berarti default 1500
	Sections   int     // jumlah bagian kursi; 0 berarti default 20
	HumanScale float64 // pengali jumlah manusia; 0 berarti tanpa manusia
	BotScale   float64 // pengali jumlah bot; 0 berarti tanpa bot
}

// DefaultConfig mengembalikan war standar untuk seed tertentu.
func DefaultConfig(seed int64) Config {
	return Config{Seed: seed, Stock: 1500, Sections: 20, HumanScale: 1, BotScale: 1}
}

// SessionInfo adalah label sebuah session untuk evaluasi. Policy tidak boleh
// memakainya untuk memutuskan, kecuali di test atau saat merekam data latih.
type SessionInfo struct {
	Label    int    `json:"label"`    // 0 manusia, 1 bot, -1 session tidak dikenal
	Family   string `json:"family"`   // "human", "script", "headless", "farm", "mimic"
	Persona  string `json:"persona"`  // persona manusia, atau nama keluarga untuk bot
	Operator int    `json:"operator"` // pemilik session; sama untuk semua session hasil rotasi
}

/*
War adalah satu penjualan tiket yang disimulasikan. Engine-nya event-driven,
satu goroutine, dengan min-heap request berurutan (T, seq), jadi hasilnya
deterministik untuk seed yang sama.

Pointer *Request yang diberikan ke Policy dan Trace hanya berlaku selama
panggilan itu; engine memakai ulang memorinya untuk request berikutnya.
*/
type War struct {
	// Trace, kalau diisi, dipanggil setelah Observe untuk setiap request.
	Trace func(req *Request, st Status)

	cfg  Config
	zipf []float64

	// keadaan site
	left      []int
	remaining int
	soldOutAt int64
	soldOut   bool

	// engine
	q      queue
	seq    uint64
	cur    Request
	ran    bool
	count  int64
	routes [8]int64

	// populasi
	sess   []session
	agents []*agent
	ops    int

	// pool /24 yang dipakai bersama banyak client
	vpn, campus, cgnat []uint32
}

// session adalah keadaan satu cookie di sisi site.
type session struct {
	a          *agent
	holder     bool // sudah memegang kursi
	challenged bool // pernah di-challenge
}

// New menyiapkan war beserta populasinya. Info sudah bisa dipakai setelah New.
func New(cfg Config) *War {
	if cfg.Stock <= 0 {
		cfg.Stock = 1500
	}
	if cfg.Sections <= 0 {
		cfg.Sections = 20
	}
	w := &War{cfg: cfg, zipf: zipfWeights(cfg.Sections)}
	w.build()
	return w
}

// Config mengembalikan konfigurasi war setelah default diisi.
func (w *War) Config() Config { return w.cfg }

/*
Run menjalankan war sampai tidak ada request tersisa dan mengembalikan
hasilnya. Run boleh dipanggil lagi dengan policy lain: populasi dibangun
ulang dari seed yang sama, jadi perbandingan antar policy adil.
*/
func (w *War) Run(p Policy) Outcome {
	if w.ran {
		w.build()
	}
	w.ran = true
	for len(w.q) > 0 {
		who := w.q.pop(&w.cur)
		req := &w.cur
		challenged := p.Check(req)
		st := w.serve(req, challenged && req.Route == Hold)
		p.Observe(req, st)
		if w.Trace != nil {
			w.Trace(req, st)
		}
		w.count++
		w.routes[req.Route]++
		if who != nil {
			who.react(w, req, st)
		}
	}
	return w.outcome()
}

// serve adalah logika site: menghitung status untuk satu request.
func (w *War) serve(req *Request, challenged bool) Status {
	switch req.Route {
	case Landing, Event, Seats:
		// Halaman sesudah kursi habis menampilkan "habis", client berhenti di sini.
		if req.T >= 0 && w.remaining == 0 {
			return SoldOut
		}
	case Hold:
		return w.hold(req, challenged)
	}
	return OK
}

func (w *War) hold(req *Request, challenged bool) Status {
	s := w.session(req.Session)
	a := s.a
	a.holds++
	if a.label == 0 {
		a.attempted = true
	}
	switch {
	case req.T < 0:
		return Conflict // belum buka
	case w.remaining == 0:
		return SoldOut
	case challenged:
		a.holdsChallenged++
		a.challenged = true
		s.challenged = true
		return Challenged
	case s.holder, req.Section < 0, req.Section >= len(w.left), w.left[req.Section] == 0:
		return Conflict
	}
	w.left[req.Section]--
	w.remaining--
	s.holder = true
	a.seats++
	if w.remaining == 0 {
		w.soldOut, w.soldOutAt = true, req.T
	}
	return OK
}

/*
Id session dibuat dari nomor urut dikali konstanta ganjil (bijeksi mod 2^32),
jadi terlihat acak bagi policy tapi tetap bisa dibalik tanpa map.
*/
const idMul uint32 = 0x9E3779B1

var idInv = func() uint32 {
	x := idMul
	for range 5 {
		x *= 2 - idMul*x
	}
	return x
}()

func (w *War) newSession(a *agent) uint32 {
	w.sess = append(w.sess, session{a: a})
	a.sessions++
	return uint32(len(w.sess)) * idMul
}

func (w *War) session(id uint32) *session {
	return &w.sess[int(id*idInv)-1]
}

// Info mengembalikan label session. Aman dipanggil selama Run.
func (w *War) Info(id uint32) SessionInfo {
	i := int(id * idInv)
	if i < 1 || i > len(w.sess) {
		return SessionInfo{Label: -1, Family: "unknown", Persona: "unknown", Operator: -1}
	}
	a := w.sess[i-1].a
	return SessionInfo{Label: a.label, Family: a.family, Persona: a.persona, Operator: a.operator}
}

// rotate memberi actor session baru: Client dan operator tetap, cookie baru.
func (w *War) rotate(a *agent) {
	a.sid = w.newSession(a)
	a.seen = 0
	a.beaconOn = false
}

// remainingFront mengembalikan bagian terdepan yang masih punya kursi.
func (w *War) remainingFront() int {
	for i, n := range w.left {
		if n > 0 {
			return i
		}
	}
	return 0
}

// pickSection memilih bagian secara Zipf di antara yang masih ada di peta kursi.
func (w *War) pickSection(a *agent) int {
	sum := 0.0
	for i, n := range w.left {
		if n > 0 {
			sum += w.zipf[i]
		}
	}
	if sum == 0 {
		return 0
	}
	x := a.r.Float64() * sum
	last := 0
	for i, n := range w.left {
		if n == 0 {
			continue
		}
		if x < w.zipf[i] {
			return i
		}
		x -= w.zipf[i]
		last = i
	}
	return last
}

// event adalah request yang menunggu giliran. who nil untuk request sampingan
// (asset, beacon, ketukan ganda) yang tidak memanggil balik actor.
type event struct {
	req Request
	seq uint64
	who actor
}

// queue adalah binary min-heap event menurut (T, seq).
type queue []event

func (q queue) less(i, j int) bool {
	if q[i].req.T != q[j].req.T {
		return q[i].req.T < q[j].req.T
	}
	return q[i].seq < q[j].seq
}

func (w *War) push(req Request, who actor) {
	w.seq++
	w.q = append(w.q, event{req: req, seq: w.seq, who: who})
	q := w.q
	for i := len(q) - 1; i > 0; {
		p := (i - 1) / 2
		if !q.less(i, p) {
			break
		}
		q[i], q[p] = q[p], q[i]
		i = p
	}
}

// pop menyalin request terdepan ke dst dan mengembalikan actor-nya.
func (q *queue) pop(dst *Request) actor {
	h := *q
	*dst = h[0].req
	who := h[0].who
	n := len(h) - 1
	h[0] = h[n]
	h[n] = event{}
	h = h[:n]
	for i := 0; ; {
		l := 2*i + 1
		if l >= n {
			break
		}
		m := l
		if r := l + 1; r < n && h.less(r, l) {
			m = r
		}
		if !h.less(m, i) {
			break
		}
		h[i], h[m] = h[m], h[i]
		i = m
	}
	*q = h
	return who
}
