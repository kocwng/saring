package site_test

import (
	"net/http/httptest"
	"strings"
	"testing"

	"saring/internal/sim"
	"saring/internal/site"
)

func TestServe(t *testing.T) {
	s := site.New(3, 2) // bagian 0 dapat 2 kursi, bagian 1 dapat 1
	hold := func(T int64, sid uint32, section int) sim.Status {
		return s.Serve(&sim.Request{T: T, Session: sid, Route: sim.Hold, Section: section})
	}
	steps := []struct {
		got, want sim.Status
		what      string
	}{
		{hold(-1, 1, 0), sim.Conflict, "belum buka"},
		{hold(0, 1, 0), sim.OK, "hold pertama"},
		{hold(1, 1, 0), sim.Conflict, "session sudah memegang kursi"},
		{hold(2, 2, 5), sim.Conflict, "bagian tidak ada"},
		{hold(3, 2, -1), sim.Conflict, "body rusak"},
		{hold(4, 2, 1), sim.OK, "bagian 1"},
		{hold(5, 3, 1), sim.Conflict, "bagian 1 habis"},
		{s.Serve(&sim.Request{T: 6, Route: sim.Seats}), sim.OK, "masih ada kursi"},
		{hold(7, 3, 0), sim.OK, "kursi terakhir"},
		{hold(8, 4, 0), sim.SoldOut, "habis"},
		{s.Serve(&sim.Request{T: 9, Route: sim.Event}), sim.SoldOut, "page sesudah habis"},
		{s.Serve(&sim.Request{T: 10, Route: sim.Asset}), sim.OK, "asset tetap OK"},
		{s.Serve(&sim.Request{T: 11, Route: sim.Challenge}), sim.Challenged, "challenge salah"},
		{s.Serve(&sim.Request{T: 12, Route: sim.Challenge, Solved: true}), sim.OK, "challenge benar"},
	}
	for _, st := range steps {
		if st.got != st.want {
			t.Errorf("%s: %v, mau %v", st.what, st.got, st.want)
		}
	}
	if at, sold := s.SoldOutAt(); !sold || at != 7 || s.Remaining() != 0 {
		t.Fatalf("sold out %v di %d, sisa %d", sold, at, s.Remaining())
	}
}

func TestHandler(t *testing.T) {
	s := site.New(1, 1)
	var now int64 = 100
	h := s.Handler(func() int64 { return now })
	do := func(method, path, cookie, body string) int {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if cookie != "" {
			req.Header.Set("Cookie", cookie)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	cases := []struct {
		method, path, cookie, body string
		want                       int
	}{
		{"GET", "/", "", "", 200},
		{"GET", "/static/app.js", "", "", 200},
		{"GET", "/v1/events/42/seats", "", "", 200},
		{"POST", "/v1/telemetry", "sid=1", `{"mouse":1}`, 204},
		{"POST", "/v1/events/42/hold", "", `{"section":0}`, 400},
		{"POST", "/v1/events/42/hold", "sid=1", `rusak`, 409},
		{"POST", "/v1/events/42/hold", "sid=1", `{"section":0}`, 200},
		{"POST", "/v1/events/42/hold", "sid=2", `{"section":0}`, 410},
		{"GET", "/v1/events/42", "", "", 410},
		{"POST", "/v1/challenge", "sid=2", `{"solved":false}`, 403},
		{"POST", "/v1/challenge", "sid=2", `{"solved":true}`, 200},
		{"POST", "/v1/checkout", "sid=1", `{}`, 200},
		{"GET", "/nope", "", "", 404},
	}
	for _, c := range cases {
		if got := do(c.method, c.path, c.cookie, c.body); got != c.want {
			t.Errorf("%s %s %s: %d, mau %d", c.method, c.path, c.body, got, c.want)
		}
	}
}
