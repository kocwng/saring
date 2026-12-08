/*
Package site adalah situs tiket mainan untuk dipasangi middleware: stok per
bagian kursi seperti simulator (default 1500 kursi dibagi 20 bagian), satu
Hold sukses per session, 409 untuk bagian yang habis atau belum buka, dan
410 kalau semua kursi sudah habis. Semua state ada di memori, dijaga satu
mutex.

Logika statusnya (Serve) sengaja sama dengan sim.War.serve, supaya replay
trace lewat HTTP bisa dibandingkan dengan simulator. Bedanya cuma satu:
middleware memutuskan challenge sebelum site melihat request, jadi Hold yang
di-challenge tidak pernah sampai ke sini, termasuk Hold yang di simulator
akan dijawab 409 (belum buka) atau 410 (habis) lebih dulu.
*/
package site

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"

	"saring/internal/httpmw"
	"saring/internal/sim"
)

// Site adalah state penjualan. Aman dipakai dari banyak goroutine.
type Site struct {
	mu        sync.Mutex
	left      []int
	holders   map[uint32]struct{}
	soldOutAt int64

	stock     int
	remaining atomic.Int64 // ditulis di bawah mu, dibaca tanpa lock oleh page view
}

/*
New membuat site dengan stok yang dibagi rata ke beberapa bagian, sisa
pembagian masuk ke bagian terdepan (sama seperti simulator).
*/
func New(stock, sections int) *Site {
	s := &Site{left: make([]int, sections), holders: map[uint32]struct{}{}, stock: stock}
	for i := range s.left {
		s.left[i] = stock / sections
		if i < stock%sections {
			s.left[i]++
		}
	}
	s.remaining.Store(int64(stock))
	return s
}

// Serve menghitung status untuk satu request yang lolos middleware.
func (s *Site) Serve(req *sim.Request) sim.Status {
	switch req.Route {
	case sim.Landing, sim.Event, sim.Seats:
		if req.T >= 0 && s.remaining.Load() == 0 {
			return sim.SoldOut
		}
	case sim.Hold:
		return s.hold(req)
	case sim.Challenge:
		if !req.Solved {
			return sim.Challenged
		}
	}
	return sim.OK
}

func (s *Site) hold(req *sim.Request) sim.Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	if req.T < 0 {
		return sim.Conflict // belum buka
	}
	if s.remaining.Load() == 0 {
		return sim.SoldOut
	}
	if _, ok := s.holders[req.Session]; ok || req.Section < 0 || req.Section >= len(s.left) || s.left[req.Section] == 0 {
		return sim.Conflict
	}
	s.left[req.Section]--
	s.holders[req.Session] = struct{}{}
	if s.remaining.Add(-1) == 0 {
		s.soldOutAt = req.T
	}
	return sim.OK
}

// Remaining adalah jumlah kursi yang belum terjual.
func (s *Site) Remaining() int { return int(s.remaining.Load()) }

// SoldOutAt mengembalikan T kursi terakhir terjual, atau false kalau belum habis.
func (s *Site) SoldOutAt() (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.soldOutAt, s.remaining.Load() == 0
}

// Stock adalah stok awal.
func (s *Site) Stock() int { return s.stock }

/*
Handler membungkus Serve sebagai HTTP. now memberi T dalam ms, sebaiknya
jam yang sama dengan middleware. Session dibaca dari cookie sid yang sudah
dijamin ada oleh middleware; tanpa middleware, request tanpa sid ke Hold
dijawab 400.
*/
func (s *Site) Handler(now func() int64) http.Handler {
	mux := http.NewServeMux()
	page := func(route sim.Route, body func(r *http.Request) []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			req := sim.Request{T: now(), Route: route}
			st := s.Serve(&req)
			if st != sim.OK {
				writeStatus(w, st)
				return
			}
			w.Header()["Content-Type"] = jsonType
			w.Write(body(r))
		}
	}
	mux.HandleFunc("GET /{$}", page(sim.Landing, func(*http.Request) []byte { return landingBody }))
	mux.HandleFunc("GET /static/", func(w http.ResponseWriter, r *http.Request) {
		w.Header()["Content-Type"] = jsType
		w.Write(assetBody)
	})
	mux.HandleFunc("GET /v1/events/{id}", page(sim.Event, func(*http.Request) []byte { return eventBody }))
	mux.HandleFunc("GET /v1/events/{id}/seats", page(sim.Seats, func(*http.Request) []byte { return s.seatsJSON() }))
	mux.HandleFunc("POST /v1/telemetry", func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, io.LimitReader(r.Body, 4096))
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /v1/events/{id}/hold", func(w http.ResponseWriter, r *http.Request) {
		sid, ok := httpmw.SessionID(r)
		if !ok {
			http.Error(w, "missing sid", http.StatusBadRequest)
			return
		}
		var b struct{ Section *int }
		req := sim.Request{T: now(), Session: sid, Route: sim.Hold, Section: -1}
		if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&b) == nil && b.Section != nil {
			req.Section = *b.Section
		}
		st := s.Serve(&req)
		if st != sim.OK {
			writeStatus(w, st)
			return
		}
		w.Header()["Content-Type"] = jsonType
		w.Write(heldBody)
	})
	mux.HandleFunc("POST /v1/checkout", func(w http.ResponseWriter, r *http.Request) {
		w.Header()["Content-Type"] = jsonType
		w.Write(okBody)
	})
	mux.HandleFunc("POST /v1/challenge", func(w http.ResponseWriter, r *http.Request) {
		var b struct{ Solved bool }
		json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&b)
		req := sim.Request{T: now(), Route: sim.Challenge, Solved: b.Solved}
		if st := s.Serve(&req); st != sim.OK {
			writeStatus(w, st)
			return
		}
		w.Header()["Content-Type"] = jsonType
		w.Write(okBody)
	})
	return mux
}

func (s *Site) seatsJSON() []byte {
	b := make([]byte, 0, 128)
	b = append(b, `{"left":[`...)
	s.mu.Lock()
	for i, n := range s.left {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendInt(b, int64(n), 10)
	}
	s.mu.Unlock()
	return append(b, "]}\n"...)
}

// Code adalah kode HTTP untuk status site.
func Code(st sim.Status) int {
	switch st {
	case sim.Conflict:
		return http.StatusConflict
	case sim.SoldOut:
		return http.StatusGone
	case sim.Challenged:
		return http.StatusForbidden
	}
	return http.StatusOK
}

func writeStatus(w http.ResponseWriter, st sim.Status) {
	w.Header()["Content-Type"] = jsonType
	w.WriteHeader(Code(st))
	w.Write(errBody[st])
}

var (
	jsonType    = []string{"application/json"}
	jsType      = []string{"text/javascript"}
	landingBody = []byte(`{"page":"landing"}` + "\n")
	assetBody   = []byte("/* asset */\n")
	eventBody   = []byte(`{"event":"42","sale":"open"}` + "\n")
	heldBody    = []byte(`{"held":true}` + "\n")
	okBody      = []byte(`{"ok":true}` + "\n")
	errBody     = [...][]byte{
		sim.OK:         okBody,
		sim.Conflict:   []byte(`{"error":"conflict"}` + "\n"),
		sim.SoldOut:    []byte(`{"error":"sold_out"}` + "\n"),
		sim.Challenged: []byte(`{"error":"challenge_failed"}` + "\n"),
	}
)
