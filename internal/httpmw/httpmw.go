/*
Package httpmw memasang sim.Policy sebagai middleware HTTP biasa. Setiap
request HTTP dipetakan menjadi *sim.Request (session, waktu, atribut client,
route, isi body), lalu dilewatkan ke Policy yang sama persis dengan yang
dipakai simulator: Check sebelum handler, Observe sesudahnya dengan status
yang benar-benar ditulis handler.

Jalur panasnya dibuat tanpa alokasi untuk request dari session yang sudah
punya cookie: state per request (sim.Request, sim.Client, pembungkus
ResponseWriter, buffer body) diambil dari sync.Pool dan semua parsing
header bekerja di atas substring.
*/
package httpmw

import (
	"io"
	"math/bits"
	"math/rand/v2"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"saring/internal/sim"
)

// DefaultMaxBody adalah batas body JSON yang dibaca middleware.
const DefaultMaxBody = 1024

// Options mengatur middleware. Nilai nol aman dipakai kecuali Open.
type Options struct {
	/*
		Open adalah jam penjualan dibuka (T=0). Ambil dari time.Now() supaya
		membawa bacaan monotonic; lihat Clock.
	*/
	Open time.Time

	/*
		Now, kalau diisi, menggantikan Open sebagai sumber T (ms). Dipakai test
		dan replay trace yang butuh jam deterministik atau dipercepat.
	*/
	Now func() int64

	/*
		TrustedProxies adalah alamat edge (CDN, load balancer) yang boleh
		mengirim X-Forwarded-For dan header X-Edge-*. Kosong berarti tidak ada
		edge yang dipercaya dan semua header itu diabaikan.
	*/
	TrustedProxies []netip.Prefix

	/*
		MaxBody adalah batas body untuk route ber-body. Nol berarti
		DefaultMaxBody. Body yang lebih besar ditolak dengan 413.
	*/
	MaxBody int
}

/*
Clock menghitung T dalam milidetik sejak Open. time.Since memakai bacaan
monotonic yang dibawa Open (selama Open berasal dari time.Now() atau hasil
Add darinya), jadi T tidak ikut lompat kalau jam dinding mesin dikoreksi NTP.
Pembulatan ke bawah, supaya 0,4 ms sebelum buka tetap T=-1, bukan 0.
*/
type Clock struct {
	Open time.Time
}

// Now mengembalikan T saat ini dalam ms.
func (c Clock) Now() int64 {
	d := int64(time.Since(c.Open))
	q := d / 1e6
	if d%1e6 < 0 {
		q--
	}
	return q
}

/*
Middleware membungkus handler dengan Policy. Nilainya http.Handler, plus
Stats untuk counter. Aman dipakai dari banyak goroutine selama Policy-nya
aman (semua policy di internal/policy memakai features.Tracker yang di-shard).
*/
type Middleware struct {
	next    http.Handler
	p       sim.Policy
	now     func() int64
	trusted []netip.Prefix
	maxBody int
	pool    sync.Pool

	requests, passthrough, holds, challenged atomic.Int64
	newSessions, tooLarge                    atomic.Int64
	decision                                 [64]atomic.Int64
}

// state adalah semua memori per request yang didaur ulang lewat pool.
type state struct {
	req    sim.Request
	client sim.Client
	rw     statusWriter
	body   bodyReader
	buf    []byte
}

// New membungkus next dengan Policy p.
func New(next http.Handler, p sim.Policy, opts Options) *Middleware {
	m := &Middleware{next: next, p: p, trusted: opts.TrustedProxies, maxBody: opts.MaxBody}
	if m.maxBody <= 0 {
		m.maxBody = DefaultMaxBody
	}
	m.now = opts.Now
	if m.now == nil {
		m.now = Clock{Open: opts.Open}.Now
	}
	size := m.maxBody + 1 // satu byte lebih untuk mendeteksi body kebesaran
	m.pool.New = func() any { return &state{buf: make([]byte, size)} }
	return m
}

// Nama header dalam bentuk kanonik, supaya bisa dibaca langsung dari map.
var (
	hdrXFF   = http.CanonicalHeaderKey("X-Forwarded-For")
	hdrASN   = http.CanonicalHeaderKey("X-Edge-ASN-Class")
	hdrOrder = http.CanonicalHeaderKey("X-Edge-Header-Order")
)

var (
	jsonType      = []string{"application/json"}
	challengeBody = []byte(`{"challenge":"required","verify":"/v1/challenge"}` + "\n")
	tooLargeBody  = []byte(`{"error":"body too large"}` + "\n")
)

func (m *Middleware) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	route, ok := RouteOf(r.Method, r.URL.Path)
	if !ok {
		m.passthrough.Add(1)
		m.next.ServeHTTP(w, r)
		return
	}
	st := m.pool.Get().(*state)
	req := &st.req
	*req = sim.Request{T: m.now(), Client: &st.client, Route: route}

	sid, ok := SessionID(r)
	if !ok {
		sid = m.issue(w, r)
	}
	req.Session = sid
	m.clientOf(r, &st.client)

	if route == sim.Beacon || route == sim.Hold || route == sim.Challenge {
		n, over := readBody(r.Body, st.buf)
		if over {
			m.tooLarge.Add(1)
			w.Header()["Content-Type"] = jsonType
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			w.Write(tooLargeBody)
			m.pool.Put(st)
			return
		}
		parseBody(st.buf[:n], req)
		// Body sudah habis dibaca; handler membaca salinan yang sama dari buffer.
		st.body = bodyReader{b: st.buf[:n]}
		r.Body = &st.body
	}
	m.requests.Add(1)

	var challenge bool
	if route == sim.Hold {
		m.holds.Add(1)
		start := time.Now()
		challenge = m.p.Check(req)
		ns := time.Since(start).Nanoseconds()
		m.decision[bits.Len64(uint64(max(ns, 0)))].Add(1)
	} else {
		m.p.Check(req) // kontrak Policy: Check untuk setiap request, hasilnya diabaikan
	}

	if challenge {
		m.challenged.Add(1)
		w.Header()["Content-Type"] = jsonType
		w.WriteHeader(http.StatusForbidden)
		w.Write(challengeBody)
		m.p.Observe(req, sim.Challenged)
		m.pool.Put(st)
		return
	}

	st.rw = statusWriter{ResponseWriter: w}
	m.next.ServeHTTP(&st.rw, r)
	code := st.rw.code
	if code == 0 {
		code = http.StatusOK // handler tidak menulis apa pun: net/http mengirim 200
	}
	m.p.Observe(req, StatusOf(code))
	st.rw = statusWriter{}
	st.body = bodyReader{}
	m.pool.Put(st)
}

/*
StatusOf memetakan kode HTTP ke sim.Status. Simulator hanya punya empat
status, dan bagi feature yang penting cuma dua hal: Conflict dihitung, dan
Challenge yang dijawab OK membuat session verified. Kode lain di luar 2xx,
409, dan 410 (400, 403, 404, 5xx, redirect) dipetakan ke Challenged karena
artinya sama bagi Tracker: bukan keberhasilan dan bukan conflict.
*/
func StatusOf(code int) sim.Status {
	switch {
	case code >= 200 && code < 300:
		return sim.OK
	case code == http.StatusConflict:
		return sim.Conflict
	case code == http.StatusGone:
		return sim.SoldOut
	}
	return sim.Challenged
}

/*
issue membuat session baru: id acak 32 bit, dikirim lewat Set-Cookie, dan
ditempelkan juga ke header Cookie request ini supaya handler di belakang
melihat session yang sama sejak request pertama. Ini satu-satunya jalur
yang mengalokasi, dan hanya sekali per session.
*/
func (m *Middleware) issue(w http.ResponseWriter, r *http.Request) uint32 {
	var sid uint32
	for sid == 0 {
		sid = rand.Uint32()
	}
	v := strconv.FormatUint(uint64(sid), 10)
	h := w.Header()
	h["Set-Cookie"] = append(h["Set-Cookie"], "sid="+v+"; Path=/; HttpOnly; SameSite=Lax")
	r.Header["Cookie"] = append(r.Header["Cookie"], "sid="+v)
	m.newSessions.Add(1)
	return sid
}

/*
SessionID membaca cookie sid dari header Cookie tanpa alokasi (r.Cookie
mem-parse semua cookie ke slice baru). Nilai yang bukan angka uint32 dianggap
tidak ada, dan middleware akan memberi session baru.
*/
func SessionID(r *http.Request) (uint32, bool) {
	for _, line := range r.Header["Cookie"] {
		for len(line) > 0 {
			var part string
			if i := strings.IndexByte(line, ';'); i >= 0 {
				part, line = line[:i], line[i+1:]
			} else {
				part, line = line, ""
			}
			part = strings.TrimSpace(part)
			if len(part) > 4 && part[:4] == "sid=" {
				if v, ok := parseUint32(part[4:]); ok {
					return v, true
				}
			}
		}
	}
	return 0, false
}

func parseUint32(s string) (uint32, bool) {
	if len(s) == 0 || len(s) > 10 {
		return 0, false
	}
	var v uint64
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		v = v*10 + uint64(c-'0')
	}
	if v > 1<<32-1 {
		return 0, false
	}
	return uint32(v), true
}

/*
clientOf mengisi atribut client. Atribut jaringan (IP asli, kelas ASN, dan
vonis urutan header) hanya dipercaya kalau koneksi datang dari edge yang
terdaftar di TrustedProxies, seperti di produksi di belakang CDN atau reverse
proxy. Tanpa syarat ini siapa pun bisa mengirim "X-Edge-ASN-Class: residential"
sendiri. Konsekuensinya origin harus hanya bisa dicapai lewat edge (firewall),
karena request langsung mendapat nilai netral.

Kenapa urutan header harus dinilai di edge: net/http mem-parse header ke
map[string][]string dan menormalkan huruf besar kecilnya, jadi urutan asli
dan kapitalisasi sudah hilang sebelum handler mana pun berjalan. Fingerprint
seperti JA4H (dan JA4 untuk TLS ClientHello) butuh byte mentah, dan yang
melihat byte mentah adalah edge. Edge cukup mengirim vonisnya: "browser"
kalau urutan cocok dengan browser yang diklaim User-Agent, "odd" kalau tidak.

Nilai netral kalau header edge tidak ada: ASN residential dan urutan header
browser. Pilihan ini sengaja longgar, supaya edge yang salah konfigurasi
tidak membuat semua manusia kena challenge. Feature perilaku tetap jalan.
*/
func (m *Middleware) clientOf(r *http.Request, c *sim.Client) {
	*c = sim.Client{ASN: sim.Residential, BrowserHeaders: true}
	h := r.Header
	c.UA = ParseUA(first(h["User-Agent"]))
	c.AcceptLanguage = first(h["Accept-Language"]) != ""

	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return // RemoteAddr tidak dikenal (misalnya unix socket): IP 0
	}
	addr := ap.Addr().Unmap()
	if m.isTrusted(addr) {
		addr = m.forwardedFor(h[hdrXFF], addr)
		switch first(h[hdrASN]) {
		case "mobile":
			c.ASN = sim.Mobile
		case "datacenter":
			c.ASN = sim.Datacenter
		}
		if first(h[hdrOrder]) == "odd" {
			c.BrowserHeaders = false
		}
	}
	c.IP = ipKey(addr)
}

func (m *Middleware) isTrusted(a netip.Addr) bool {
	for _, p := range m.trusted {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

/*
forwardedFor mencari IP client di X-Forwarded-For dari kanan ke kiri: entri
paling kanan ditulis proxy terdekat, jadi entri yang masih proxy tepercaya
dilewati, dan entri pertama yang bukan proxy tepercaya adalah client. Entri
di kirinya bisa dikarang client sendiri, jadi tidak dipakai. Kalau ada entri
yang tidak valid, pencarian berhenti dan memakai alamat terakhir yang sah.
*/
func (m *Middleware) forwardedFor(lines []string, peer netip.Addr) netip.Addr {
	cur := peer
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		for len(line) > 0 {
			var part string
			if j := strings.LastIndexByte(line, ','); j >= 0 {
				part, line = line[j+1:], line[:j]
			} else {
				part, line = line, ""
			}
			a, err := netip.ParseAddr(strings.TrimSpace(part))
			if err != nil {
				return cur
			}
			a = a.Unmap()
			cur = a
			if !m.isTrusted(a) {
				return a
			}
		}
	}
	return cur
}

/*
ipKey memadatkan alamat ke uint32 seperti sim.Client.IP, dengan 24 bit atas
sebagai "subnet" untuk feature subnet_sessions_60s. IPv4 dipakai apa adanya
(/24). Untuk IPv6, satu pelanggan biasanya mendapat /48 sampai /64, jadi 24
bit atas diisi hash dari /48 dan 8 bit bawah dari byte ke-8 (bagian /64).
*/
func ipKey(a netip.Addr) uint32 {
	if a.Is4() {
		b := a.As4()
		return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	}
	if !a.IsValid() {
		return 0
	}
	b := a.As16()
	h := uint32(2166136261) // FNV-1a
	for _, x := range b[:6] {
		h = (h ^ uint32(x)) * 16777619
	}
	return h<<8 | uint32(b[7])
}

/*
ParseUA memetakan User-Agent ke keluarga sim.UA dengan pencocokan substring
yang eksplisit, berurutan dari yang paling spesifik. Bagi feature yang
penting hanya tiga kelas: browser, script (ua_script), dan headless
(ua_headless). Keputusan untuk kasus yang tidak dikenal:

  - User-Agent kosong dianggap script (Curl): semua browser mengirim UA.
  - UA yang tidak diawali "Mozilla/" dan tidak cocok dengan apa pun dianggap
    script (PythonRequests sebagai wakil): okhttp, axios, Java, Wget,
    aiohttp, Scrapy, dan semacamnya. Browser modern selalu diawali "Mozilla/".
  - UA "Mozilla/..." yang tidak dikenali dianggap browser (Chrome). Salah
    menuduh browser langka sebagai script langsung menyalakan rule ua_script
    dan menantang manusia, sedangkan bot yang memalsukan UA browser memang
    harus ditangkap feature lain, bukan dari UA.
*/
func ParseUA(ua string) sim.UA {
	switch {
	case ua == "":
		return sim.Curl
	case !strings.HasPrefix(ua, "Mozilla/"):
		switch {
		case strings.HasPrefix(ua, "python-requests/"):
			return sim.PythonRequests
		case strings.HasPrefix(ua, "curl/"):
			return sim.Curl
		case strings.HasPrefix(ua, "Go-http-client/"):
			return sim.GoHTTP
		}
		return sim.PythonRequests
	}
	/*
		Mayoritas trafik adalah Chromium, jadi "Chrome/" dicari sekali saja dan
		sisanya diputuskan dari posisinya, bukan dengan memindai ulang seluruh UA.
	*/
	if i := strings.Index(ua, "Chrome/"); i >= 0 {
		switch {
		case i >= 8 && ua[i-8:i] == "Headless":
			return sim.HeadlessChrome
		case strings.Contains(ua[:i], "Android"):
			return sim.ChromeAndroid
		}
		return sim.Chrome // termasuk Edge, Opera, Brave, Samsung Internet
	}
	switch {
	case strings.Contains(ua, "Firefox/"):
		return sim.Firefox
	case strings.Contains(ua, "iPhone") || strings.Contains(ua, "iPad"):
		return sim.MobileSafari // termasuk Chrome iOS (CriOS), yang juga WebKit
	case strings.Contains(ua, "Safari/"):
		return sim.Safari
	}
	return sim.Chrome
}

// SampleUA adalah contoh User-Agent per keluarga, yang dipetakan balik oleh ParseUA.
var SampleUA = [...]string{
	sim.Chrome:         "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36",
	sim.Safari:         "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Safari/605.1.15",
	sim.Firefox:        "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:133.0) Gecko/20100101 Firefox/133.0",
	sim.MobileSafari:   "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1",
	sim.ChromeAndroid:  "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36",
	sim.HeadlessChrome: "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/131.0.0.0 Safari/537.36",
	sim.PythonRequests: "python-requests/2.32.3",
	sim.Curl:           "curl/8.7.1",
	sim.GoHTTP:         "Go-http-client/1.1",
}

// ASNClass adalah nilai header X-Edge-ASN-Class per sim.ASN.
var ASNClass = [...]string{sim.Residential: "residential", sim.Mobile: "mobile", sim.Datacenter: "datacenter"}

/*
RouteOf memetakan method dan path ke route simulator. Request di luar tabel
ini (404, health check, endpoint admin) tidak dihitung sebagai feature dan
langsung diteruskan ke handler.
*/
func RouteOf(method, path string) (sim.Route, bool) {
	switch method {
	case http.MethodGet:
		switch {
		case path == "/":
			return sim.Landing, true
		case len(path) > len("/static/") && strings.HasPrefix(path, "/static/"):
			return sim.Asset, true
		}
		if tail, slash, ok := eventPath(path); ok {
			switch {
			case !slash:
				return sim.Event, true
			case tail == "seats":
				return sim.Seats, true
			}
		}
	case http.MethodPost:
		switch path {
		case "/v1/telemetry":
			return sim.Beacon, true
		case "/v1/checkout":
			return sim.Checkout, true
		case "/v1/challenge":
			return sim.Challenge, true
		}
		if tail, slash, ok := eventPath(path); ok && slash && tail == "hold" {
			return sim.Hold, true
		}
	}
	return 0, false
}

// eventPath memecah "/v1/events/{id}[/tail]"; ok kalau id tidak kosong.
func eventPath(path string) (tail string, slash, ok bool) {
	rest, found := strings.CutPrefix(path, "/v1/events/")
	if !found {
		return "", false, false
	}
	id, tail, slash := strings.Cut(rest, "/")
	return tail, slash, id != ""
}

/*
readBody membaca body ke buf. buf satu byte lebih besar dari batas, jadi
kalau buf penuh berarti body melebihi batas (over). Sisa body tidak dibaca;
net/http akan menutup koneksi kalau sisanya terlalu banyak untuk dibuang.
*/
func readBody(body io.ReadCloser, buf []byte) (n int, over bool) {
	if body == nil || body == http.NoBody {
		return 0, false
	}
	for n < len(buf) {
		k, err := body.Read(buf[n:])
		n += k
		if err != nil {
			break
		}
	}
	return n, n == len(buf)
}

// bodyReader memberi handler salinan body yang sudah dibaca middleware.
type bodyReader struct {
	b   []byte
	off int
}

func (b *bodyReader) Read(p []byte) (int, error) {
	if b.off >= len(b.b) {
		return 0, io.EOF
	}
	n := copy(p, b.b[b.off:])
	b.off += n
	return n, nil
}

func (b *bodyReader) Close() error { return nil }

/*
statusWriter mencatat kode status pertama yang ditulis handler. Kode 1xx
(misalnya 103 Early Hints) bukan jawaban akhir, jadi dilewati.
*/
type statusWriter struct {
	http.ResponseWriter
	code int
}

func (s *statusWriter) WriteHeader(code int) {
	if s.code == 0 && code >= 200 {
		s.code = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	if s.code == 0 {
		s.code = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

// Unwrap supaya http.ResponseController tetap bisa Flush dan lainnya.
func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// Stats adalah potret counter middleware.
type Stats struct {
	Requests    int64 `json:"requests"`    // request yang dipetakan ke route
	Passthrough int64 `json:"passthrough"` // request di luar tabel route
	Holds       int64 `json:"holds"`
	Challenged  int64 `json:"challenged"`
	NewSessions int64 `json:"new_sessions"` // cookie sid yang diterbitkan
	TooLarge    int64 `json:"too_large"`    // ditolak 413

	// Decision adalah histogram durasi Check untuk Hold.
	Decision Histogram `json:"-"`
}

/*
Stats mengembalikan potret counter. Tiap counter dibaca atomik, tapi tidak
bersamaan satu sama lain.
*/
func (m *Middleware) Stats() Stats {
	s := Stats{
		Requests:    m.requests.Load(),
		Passthrough: m.passthrough.Load(),
		Holds:       m.holds.Load(),
		Challenged:  m.challenged.Load(),
		NewSessions: m.newSessions.Load(),
		TooLarge:    m.tooLarge.Load(),
	}
	for i := range s.Decision {
		s.Decision[i] = m.decision[i].Load()
	}
	return s
}

/*
Histogram berbasis pangkat dua: bucket i berisi durasi d dengan
bits.Len64(d) == i, yaitu 2^(i-1) <= d < 2^i ns. Kasar (resolusi 2x), tapi
cukup untuk menjawab "di bawah satu milidetik atau tidak" tanpa lock.
*/
type Histogram [64]int64

// Count adalah jumlah sampel.
func (h *Histogram) Count() int64 {
	var n int64
	for _, c := range h {
		n += c
	}
	return n
}

// Quantile mengembalikan batas atas bucket yang memuat kuantil q, dalam ns.
func (h *Histogram) Quantile(q float64) int64 {
	n := h.Count()
	if n == 0 {
		return 0
	}
	rank := int64(q*float64(n-1)) + 1
	var cum int64
	for i, c := range h {
		cum += c
		if cum >= rank {
			if i == 0 {
				return 0
			}
			return 1<<i - 1
		}
	}
	return 1<<63 - 1
}

func first(v []string) string {
	if len(v) == 0 {
		return ""
	}
	return v[0]
}
