/*
Package replay merekam request dari satu war simulasi dan mengubahnya
menjadi request HTTP/1.1 mentah, lengkap dengan cookie sid dan header edge
yang dibaca httpmw. Dipakai cmd/loadgen dan benchmark middleware.

Pointer *sim.Request dari hook Trace hanya berlaku selama callback, jadi
yang disimpan adalah salinan nilainya dalam bentuk Record yang ringkas.
*/
package replay

import (
	"math"
	"strconv"
	"time"

	"saring/internal/httpmw"
	"saring/internal/sim"
)

// Record adalah salinan satu request simulasi beserta atribut client-nya.
type Record struct {
	T                  int64
	Session            uint32
	IP                 uint32
	Mouse, Keys, Touch uint16
	Section            int16
	Route              sim.Route
	ASN                sim.ASN
	UA                 sim.UA
	Flags              uint8
}

// Bit di Record.Flags.
const (
	AcceptLanguage uint8 = 1 << iota
	BrowserHeaders
	Solved
)

// FromRequest menyalin req. Aman dipanggil dari hook Trace.
func FromRequest(req *sim.Request) Record {
	c := req.Client
	r := Record{
		T: req.T, Session: req.Session, IP: c.IP,
		Mouse: req.Mouse, Keys: req.Keys, Touch: req.Touch,
		Section: int16(req.Section), Route: req.Route, ASN: c.ASN, UA: c.UA,
	}
	if c.AcceptLanguage {
		r.Flags |= AcceptLanguage
	}
	if c.BrowserHeaders {
		r.Flags |= BrowserHeaders
	}
	if req.Solved {
		r.Flags |= Solved
	}
	return r
}

// Request membangun ulang sim.Request; c diisi dengan Client-nya.
func (r *Record) Request(c *sim.Client) sim.Request {
	*c = sim.Client{IP: r.IP, ASN: r.ASN, UA: r.UA, AcceptLanguage: r.Flags&AcceptLanguage != 0, BrowserHeaders: r.Flags&BrowserHeaders != 0}
	return sim.Request{
		T: r.T, Session: r.Session, Client: c, Route: r.Route,
		Mouse: r.Mouse, Keys: r.Keys, Touch: r.Touch,
		Section: int(r.Section), Solved: r.Flags&Solved != 0,
	}
}

// Capture menjalankan war dengan policy p dan merekam semua request beserta statusnya.
func Capture(w *sim.War, p sim.Policy) ([]Record, []sim.Status, sim.Outcome) {
	var recs []Record
	var sts []sim.Status
	w.Trace = func(req *sim.Request, st sim.Status) {
		recs = append(recs, FromRequest(req))
		sts = append(sts, st)
	}
	o := w.Run(p)
	w.Trace = nil
	return recs, sts, o
}

var methodPath = [...]string{
	sim.Landing:   "GET / HTTP/1.1\r\n",
	sim.Asset:     "GET /static/app.js HTTP/1.1\r\n",
	sim.Event:     "GET /v1/events/42 HTTP/1.1\r\n",
	sim.Seats:     "GET /v1/events/42/seats HTTP/1.1\r\n",
	sim.Beacon:    "POST /v1/telemetry HTTP/1.1\r\n",
	sim.Hold:      "POST /v1/events/42/hold HTTP/1.1\r\n",
	sim.Checkout:  "POST /v1/checkout HTTP/1.1\r\n",
	sim.Challenge: "POST /v1/challenge HTTP/1.1\r\n",
}

/*
AppendHTTP menulis r sebagai request HTTP/1.1 mentah ke b. Session dikirim
sebagai cookie sid (id session simulasi, jadi middleware melihat session yang
sama dengan simulator), IP lewat X-Forwarded-For, dan atribut yang di
produksi dinilai edge lewat X-Edge-ASN-Class dan X-Edge-Header-Order.
*/
func AppendHTTP(b []byte, r *Record) []byte {
	b = append(b, methodPath[r.Route]...)
	b = append(b, "Host: site\r\nUser-Agent: "...)
	b = append(b, httpmw.SampleUA[r.UA]...)
	b = append(b, "\r\n"...)
	if r.Flags&AcceptLanguage != 0 {
		b = append(b, "Accept-Language: id-ID,id;q=0.9,en;q=0.8\r\n"...)
	}
	b = append(b, "Cookie: sid="...)
	b = strconv.AppendUint(b, uint64(r.Session), 10)
	b = append(b, "\r\nX-Forwarded-For: "...)
	b = appendIP(b, r.IP)
	b = append(b, "\r\nX-Edge-ASN-Class: "...)
	b = append(b, httpmw.ASNClass[r.ASN]...)
	if r.Flags&BrowserHeaders != 0 {
		b = append(b, "\r\nX-Edge-Header-Order: browser\r\n"...)
	} else {
		b = append(b, "\r\nX-Edge-Header-Order: odd\r\n"...)
	}

	var body [64]byte
	bb := body[:0]
	switch r.Route {
	case sim.Beacon:
		bb = append(bb, `{"mouse":`...)
		bb = strconv.AppendUint(bb, uint64(r.Mouse), 10)
		bb = append(bb, `,"keys":`...)
		bb = strconv.AppendUint(bb, uint64(r.Keys), 10)
		bb = append(bb, `,"touch":`...)
		bb = strconv.AppendUint(bb, uint64(r.Touch), 10)
		bb = append(bb, '}')
	case sim.Hold:
		bb = append(bb, `{"section":`...)
		bb = strconv.AppendInt(bb, int64(r.Section), 10)
		bb = append(bb, '}')
	case sim.Challenge:
		bb = strconv.AppendBool(append(bb, `{"solved":`...), r.Flags&Solved != 0)
		bb = append(bb, '}')
	case sim.Checkout:
		bb = append(bb, `{}`...)
	}
	if len(bb) > 0 {
		b = append(b, "Content-Type: application/json\r\nContent-Length: "...)
		b = strconv.AppendInt(b, int64(len(bb)), 10)
		b = append(b, "\r\n\r\n"...)
		return append(b, bb...)
	}
	return append(b, "\r\n"...)
}

func appendIP(b []byte, ip uint32) []byte {
	for i := 3; i >= 0; i-- {
		b = strconv.AppendUint(b, uint64(ip>>(8*i)&0xff), 10)
		if i > 0 {
			b = append(b, '.')
		}
	}
	return b
}

/*
Schedule adalah jam replay yang dipadatkan sepotong-sepotong: T maju Fast
kali lebih cepat dari jam dinding selama T < Until, lalu Slow kali sesudahnya.
Trace war panjang (sekitar sepuluh menit sebelum buka) tetapi ramainya hanya
di sekitar jam buka, jadi bagian sepi bisa dipercepat banyak tanpa melewati
kapasitas, sedangkan lonjakan di sekitar T=0 diputar lebih pelan supaya
jadwalnya tetap terkejar. Slow nol berarti sama dengan Fast.
*/
type Schedule struct {
	Fast  float64 `json:"fast"`
	Until int64   `json:"until_ms"`
	Slow  float64 `json:"slow"`
}

func (s Schedule) slow() float64 {
	if s.Slow <= 0 {
		return s.Fast
	}
	return s.Slow
}

// Advance mengembalikan T sesudah d waktu dinding berlalu sejak T0.
func (s Schedule) Advance(T0 int64, d time.Duration) int64 {
	ms := float64(d) / float64(time.Millisecond)
	if T0 < s.Until {
		need := float64(s.Until-T0) / s.Fast
		if ms < need {
			return T0 + int64(math.Floor(ms*s.Fast))
		}
		ms -= need
		T0 = s.Until
	}
	return T0 + int64(math.Floor(ms*s.slow()))
}

// Wall adalah waktu dinding yang dibutuhkan T untuk maju dari T0 ke T1.
func (s Schedule) Wall(T0, T1 int64) time.Duration {
	if T1 < T0 {
		return -s.Wall(T1, T0)
	}
	var ms float64
	if T0 < s.Until {
		end := min(T1, s.Until)
		ms += float64(end-T0) / s.Fast
		T0 = end
	}
	ms += float64(T1-T0) / s.slow()
	return time.Duration(ms * float64(time.Millisecond))
}

// SpeedAt adalah pengali jam pada waktu T.
func (s Schedule) SpeedAt(T int64) float64 {
	if T < s.Until {
		return s.Fast
	}
	return s.slow()
}
