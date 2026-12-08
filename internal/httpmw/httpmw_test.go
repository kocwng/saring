package httpmw_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"saring/internal/httpmw"
	"saring/internal/model"
	"saring/internal/policy"
	"saring/internal/replay"
	"saring/internal/sim"
)

// spy adalah Policy yang merekam salinan request dan status, dan bisa dipaksa men-challenge.
type spy struct {
	mu        sync.Mutex
	checks    []sim.Request
	clients   []sim.Client
	observed  []sim.Status
	challenge bool
}

func (s *spy) Check(r *sim.Request) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := *r
	c.Client = nil
	s.checks = append(s.checks, c)
	s.clients = append(s.clients, *r.Client)
	return s.challenge
}

func (s *spy) Observe(r *sim.Request, st sim.Status) {
	s.mu.Lock()
	s.observed = append(s.observed, st)
	s.mu.Unlock()
}

var trusted = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}

func newMW(next http.Handler, p sim.Policy) *httpmw.Middleware {
	return httpmw.New(next, p, httpmw.Options{Now: func() int64 { return 1234 }, TrustedProxies: trusted})
}

func ok200(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }

func TestParseUA(t *testing.T) {
	for u, s := range httpmw.SampleUA {
		if got := httpmw.ParseUA(s); got != sim.UA(u) {
			t.Errorf("SampleUA[%v] -> %v", sim.UA(u), got)
		}
	}
	cases := map[string]sim.UA{
		"":                    sim.Curl,
		"okhttp/4.12.0":       sim.PythonRequests,
		"Wget/1.21":           sim.PythonRequests,
		"axios/1.7.2":         sim.PythonRequests,
		"Mozilla/5.0 (Weird)": sim.Chrome,
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36 Edg/131.0.0.0":          sim.Chrome,
		"Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/131.0 Mobile/15E148 Safari/604.1": sim.MobileSafari,
		"Mozilla/5.0 (Android 14; Mobile; rv:133.0) Gecko/133.0 Firefox/133.0":                                                                   sim.Firefox,
	}
	for s, want := range cases {
		if got := httpmw.ParseUA(s); got != want {
			t.Errorf("ParseUA(%q) = %v, mau %v", s, got, want)
		}
	}
}

func TestRouteOf(t *testing.T) {
	cases := []struct {
		method, path string
		route        sim.Route
		ok           bool
	}{
		{"GET", "/", sim.Landing, true},
		{"GET", "/static/app.js", sim.Asset, true},
		{"GET", "/static/", 0, false},
		{"GET", "/v1/events/42", sim.Event, true},
		{"GET", "/v1/events/42/seats", sim.Seats, true},
		{"GET", "/v1/events/", 0, false},
		{"GET", "/v1/events/42/", 0, false},
		{"POST", "/v1/events/42/hold", sim.Hold, true},
		{"GET", "/v1/events/42/hold", 0, false},
		{"POST", "/v1/events//hold", 0, false},
		{"POST", "/v1/telemetry", sim.Beacon, true},
		{"POST", "/v1/checkout", sim.Checkout, true},
		{"POST", "/v1/challenge", sim.Challenge, true},
		{"GET", "/healthz", 0, false},
		{"DELETE", "/", 0, false},
	}
	for _, c := range cases {
		r, ok := httpmw.RouteOf(c.method, c.path)
		if ok != c.ok || (ok && r != c.route) {
			t.Errorf("%s %s = %v,%v mau %v,%v", c.method, c.path, r, ok, c.route, c.ok)
		}
	}
}

func TestBodyParsing(t *testing.T) {
	cases := []struct {
		path, body string
		want       sim.Request
	}{
		{"/v1/telemetry", `{"mouse":12,"keys":3,"touch":0}`, sim.Request{Mouse: 12, Keys: 3}},
		{"/v1/telemetry", ` { "Mouse" : 70000 , "keys":-4, "extra":"x\"y", "n":null, "b":true } `, sim.Request{Mouse: 65535}},
		{"/v1/telemetry", `{"mouse":1.5}`, sim.Request{}},
		{"/v1/telemetry", `{"mouse":5,"nested":{"a":1}}`, sim.Request{}},
		{"/v1/telemetry", `{"mouse":5`, sim.Request{}},
		{"/v1/events/42/hold", `{"section":7}`, sim.Request{Section: 7}},
		{"/v1/events/42/hold", `{}`, sim.Request{Section: -1}},
		{"/v1/events/42/hold", `garbage`, sim.Request{Section: -1}},
		{"/v1/events/42/hold", ``, sim.Request{Section: -1}},
		{"/v1/challenge", `{"solved":true}`, sim.Request{Solved: true}},
		{"/v1/challenge", `{"solved":"true"}`, sim.Request{}},
	}
	for _, c := range cases {
		p := &spy{}
		var seen string
		mw := newMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			seen = string(b)
		}), p)
		mw.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", c.path, strings.NewReader(c.body)))
		got := p.checks[0]
		if got.Mouse != c.want.Mouse || got.Keys != c.want.Keys || got.Touch != c.want.Touch ||
			got.Section != c.want.Section || got.Solved != c.want.Solved {
			t.Errorf("%s %q: dapat %+v", c.path, c.body, got)
		}
		if seen != c.body {
			t.Errorf("%s %q: handler membaca body %q", c.path, c.body, seen)
		}
	}
}

func TestBodyTooLarge(t *testing.T) {
	called := false
	mw := httpmw.New(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }), &spy{}, httpmw.Options{MaxBody: 16})
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/telemetry", strings.NewReader(`{"mouse":1,"keys":2,"touch":3}`)))
	if rec.Code != http.StatusRequestEntityTooLarge || called {
		t.Fatalf("code %d, handler dipanggil %v", rec.Code, called)
	}
	if s := mw.Stats(); s.TooLarge != 1 || s.Requests != 0 {
		t.Fatalf("stats %+v", s)
	}
	// Tepat di batas masih boleh.
	rec = httptest.NewRecorder()
	mw.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/telemetry", strings.NewReader(`{"mouse":123456}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("body 16 byte: code %d", rec.Code)
	}
}

func TestSessionCookie(t *testing.T) {
	p := &spy{}
	var downstream uint32
	mw := newMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downstream, _ = httpmw.SessionID(r)
	}), p)

	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	set := rec.Result().Cookies()
	if len(set) != 1 || set[0].Name != "sid" || !set[0].HttpOnly {
		t.Fatalf("Set-Cookie %v", rec.Header()["Set-Cookie"])
	}
	issued := p.checks[0].Session
	if issued == 0 || set[0].Value != fmt.Sprint(issued) || downstream != issued {
		t.Fatalf("sid diterbitkan %d, cookie %q, handler melihat %d", issued, set[0].Value, downstream)
	}

	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Add("Cookie", "theme=dark; sid=4294967295 ; x=1")
	rec = httptest.NewRecorder()
	mw.ServeHTTP(rec, req)
	if p.checks[1].Session != 4294967295 || rec.Header().Get("Set-Cookie") != "" {
		t.Fatalf("sid dari cookie: %d, Set-Cookie %q", p.checks[1].Session, rec.Header().Get("Set-Cookie"))
	}

	for _, bad := range []string{"sid=4294967296", "sid=12a", "sid=", "xsid=5"} {
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Add("Cookie", bad)
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req)
		if rec.Header().Get("Set-Cookie") == "" {
			t.Errorf("cookie %q seharusnya diganti session baru", bad)
		}
	}
	if s := mw.Stats(); s.NewSessions != 5 {
		t.Fatalf("NewSessions %d", s.NewSessions)
	}
}

func TestClientFromEdge(t *testing.T) {
	type tc struct {
		name, remote, xff, asn, order, ua, lang string
		want                                    sim.Client
	}
	cases := []tc{
		{"edge tepercaya", "10.1.2.3:5000", "198.51.100.7", "datacenter", "odd", "curl/8.7.1", "",
			sim.Client{IP: 0xC6336407, ASN: sim.Datacenter, UA: sim.Curl, BrowserHeaders: false}},
		{"rantai proxy", "10.1.2.3:5000", "1.1.1.1, 203.0.113.9, 10.9.9.9", "mobile", "browser", httpmw.SampleUA[sim.ChromeAndroid], "id",
			sim.Client{IP: 0xCB007109, ASN: sim.Mobile, UA: sim.ChromeAndroid, AcceptLanguage: true, BrowserHeaders: true}},
		{"tidak tepercaya", "203.0.113.50:5000", "198.51.100.7", "datacenter", "odd", httpmw.SampleUA[sim.Safari], "en",
			sim.Client{IP: 0xCB007132, ASN: sim.Residential, UA: sim.Safari, AcceptLanguage: true, BrowserHeaders: true}},
		{"xff rusak", "10.1.2.3:5000", "nonsense", "", "", httpmw.SampleUA[sim.Firefox], "",
			sim.Client{IP: 0x0A010203, ASN: sim.Residential, UA: sim.Firefox, BrowserHeaders: true}},
		{"ipv4 dalam ipv6", "[::ffff:10.1.2.3]:5000", "198.51.100.7", "", "", httpmw.SampleUA[sim.Chrome], "",
			sim.Client{IP: 0xC6336407, ASN: sim.Residential, UA: sim.Chrome, BrowserHeaders: true}},
	}
	for _, c := range cases {
		p := &spy{}
		mw := newMW(http.HandlerFunc(ok200), p)
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = c.remote
		set := func(k, v string) {
			if v != "" {
				req.Header.Set(k, v)
			}
		}
		set("X-Forwarded-For", c.xff)
		set("X-Edge-ASN-Class", c.asn)
		set("X-Edge-Header-Order", c.order)
		req.Header.Set("User-Agent", c.ua)
		set("Accept-Language", c.lang)
		mw.ServeHTTP(httptest.NewRecorder(), req)
		if got := p.clients[0]; got != c.want {
			t.Errorf("%s: dapat %+v mau %+v", c.name, got, c.want)
		}
	}

	// IPv6 dari /48 yang sama jatuh ke "subnet" yang sama.
	ip := func(a string) uint32 {
		p := &spy{}
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "[" + a + "]:1"
		newMW(http.HandlerFunc(ok200), p).ServeHTTP(httptest.NewRecorder(), req)
		return p.clients[0].IP
	}
	a, b, c := ip("2001:db8:1::1"), ip("2001:db8:1:ff::2"), ip("2001:db8:2::1")
	if a>>8 != b>>8 || a>>8 == c>>8 {
		t.Errorf("subnet IPv6: %x %x %x", a, b, c)
	}
}

func TestStatusMapping(t *testing.T) {
	cases := []struct {
		write func(http.ResponseWriter)
		want  sim.Status
	}{
		{func(w http.ResponseWriter) {}, sim.OK},
		{func(w http.ResponseWriter) { w.Write([]byte("x")) }, sim.OK},
		{func(w http.ResponseWriter) { w.WriteHeader(204) }, sim.OK},
		{func(w http.ResponseWriter) { w.WriteHeader(103); w.WriteHeader(409) }, sim.Conflict},
		{func(w http.ResponseWriter) { w.WriteHeader(410) }, sim.SoldOut},
		{func(w http.ResponseWriter) { w.WriteHeader(403) }, sim.Challenged},
		{func(w http.ResponseWriter) { w.WriteHeader(500) }, sim.Challenged},
	}
	for i, c := range cases {
		p := &spy{}
		mw := newMW(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { c.write(w) }), p)
		mw.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
		if p.observed[0] != c.want {
			t.Errorf("kasus %d: %v mau %v", i, p.observed[0], c.want)
		}
	}
}

func TestPassthrough(t *testing.T) {
	p := &spy{}
	called := false
	mw := newMW(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }), p)
	mw.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/healthz", nil))
	if !called || len(p.checks) != 0 || mw.Stats().Passthrough != 1 {
		t.Fatalf("passthrough: called %v, checks %d", called, len(p.checks))
	}
}

// Rules men-challenge Hold dari datacenter; setelah challenge dijawab, Hold berikutnya lolos.
func TestChallengeFlow(t *testing.T) {
	var now int64 = 5000
	holds := 0
	mw := httpmw.New(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/events/42/hold" {
			holds++
		}
	}), policy.NewRules(), httpmw.Options{Now: func() int64 { return now }, TrustedProxies: trusted})

	send := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "10.0.0.1:1"
		req.Header.Set("Cookie", "sid=77")
		req.Header.Set("User-Agent", httpmw.SampleUA[sim.Chrome])
		req.Header.Set("Accept-Language", "id")
		req.Header.Set("X-Forwarded-For", "198.51.100.1")
		req.Header.Set("X-Edge-ASN-Class", "datacenter")
		req.Header.Set("X-Edge-Header-Order", "browser")
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req)
		now += 3000
		return rec
	}
	send("GET", "/v1/events/42/seats", "")
	rec := send("POST", "/v1/events/42/hold", `{"section":1}`)
	if rec.Code != 403 || holds != 0 || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("hold pertama: code %d, handler %d", rec.Code, holds)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body["challenge"] != "required" {
		t.Fatalf("body challenge %q", rec.Body.String())
	}
	send("POST", "/v1/challenge", `{"solved":false}`)
	if rec := send("POST", "/v1/events/42/hold", `{"section":1}`); rec.Code != 403 {
		t.Fatalf("challenge tidak terjawab tapi hold lolos")
	}
	send("POST", "/v1/challenge", `{"solved":true}`)
	if rec := send("POST", "/v1/events/42/hold", `{"section":1}`); rec.Code != 200 || holds != 1 {
		t.Fatalf("sesudah verified: code %d, handler %d", rec.Code, holds)
	}
	s := mw.Stats()
	if s.Holds != 3 || s.Challenged != 2 || s.Decision.Count() != 3 {
		t.Fatalf("stats %+v", s)
	}
}

func TestClock(t *testing.T) {
	c := httpmw.Clock{Open: time.Now().Add(time.Hour)}
	if v := c.Now(); v > -3599_000 || v < -3601_000 {
		t.Fatalf("T sebelum buka %d", v)
	}
	c = httpmw.Clock{Open: time.Now().Add(-time.Second)}
	if v := c.Now(); v < 1000 || v > 1100 {
		t.Fatalf("T sesudah buka %d", v)
	}
}

// nopWriter adalah ResponseWriter tanpa alokasi untuk test alokasi dan benchmark.
type nopWriter struct{ h http.Header }

func (w *nopWriter) Header() http.Header         { return w.h }
func (w *nopWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *nopWriter) WriteHeader(int)             {}

// rewindBody adalah body request yang bisa diputar ulang tanpa alokasi.
type rewindBody struct {
	b   []byte
	off int
}

func (r *rewindBody) Read(p []byte) (int, error) {
	if r.off >= len(r.b) {
		return 0, io.EOF
	}
	n := copy(p, r.b[r.off:])
	r.off += n
	return n, nil
}
func (r *rewindBody) Close() error { return nil }

func rawRequest(t testing.TB, rec *replay.Record) (*http.Request, *rewindBody) {
	req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(replay.AppendHTTP(nil, rec))))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(req.Body)
	req.RemoteAddr = "127.0.0.1:40000"
	return req, &rewindBody{b: b}
}

var loopback = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}

func TestNoAllocs(t *testing.T) {
	if raceEnabled {
		t.Skip("hitungan alokasi tidak stabil dengan -race")
	}
	recs := []replay.Record{
		{T: 100, Session: 9, IP: 0x01020304, Route: sim.Event, UA: sim.Chrome, Flags: replay.AcceptLanguage | replay.BrowserHeaders},
		{T: 200, Session: 9, IP: 0x01020304, Route: sim.Beacon, UA: sim.Chrome, Mouse: 40, Keys: 2, Flags: replay.AcceptLanguage | replay.BrowserHeaders},
		{T: 300, Session: 9, IP: 0x01020304, Route: sim.Hold, Section: 3, UA: sim.Curl, ASN: sim.Datacenter},
	}
	m, err := model.Load("../../model/model.json")
	if err != nil {
		t.Fatal(err)
	}
	pols := map[string]func() sim.Policy{
		"none":  func() sim.Policy { return sim.Allow{} },
		"rules": func() sim.Policy { return policy.NewRules() },
		"model": func() sim.Policy { return policy.NewModel(m, m.Threshold()) },
	}
	for name, mk := range pols {
		for i := range recs {
			req, body := rawRequest(t, &recs[i])
			var T int64 = recs[i].T
			mw := httpmw.New(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				w.WriteHeader(200)
			}), mk(), httpmw.Options{Now: func() int64 { T += 10; return T }, TrustedProxies: loopback})
			w := &nopWriter{h: http.Header{}}
			run := func() {
				body.off = 0
				req.Body = body
				clear(w.h)
				mw.ServeHTTP(w, req)
			}
			run()
			if n := testing.AllocsPerRun(200, run); n != 0 {
				t.Errorf("%s %v: %.1f alokasi per request", name, recs[i].Route, n)
			}
		}
	}
}

// Banyak goroutine memakai satu middleware dan satu policy; jalankan dengan -race.
func TestConcurrent(t *testing.T) {
	m, err := model.Load("../../model/model.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []sim.Policy{policy.NewRules(), policy.NewModel(m, m.Threshold())} {
		var mu sync.Mutex
		seen := map[uint32]int{}
		mw := httpmw.New(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			sid, _ := httpmw.SessionID(r)
			mu.Lock()
			seen[sid]++
			mu.Unlock()
		}), p, httpmw.Options{Open: time.Now(), TrustedProxies: loopback})

		const workers, each = 16, 300
		holds := 0
		for i := range each {
			if sim.Route(i%8) == sim.Hold {
				holds += workers
			}
		}
		var wg sync.WaitGroup
		for g := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range each {
					rec := replay.Record{
						Session: uint32(g*7 + i%5 + 1), IP: uint32(g) << 8, Route: sim.Route(i % 8),
						UA: sim.UA(g % 9), ASN: sim.ASN(g % 3), Section: int16(i % 20), Mouse: uint16(i),
						Flags: uint8(i % 8),
					}
					req, body := rawRequest(t, &rec)
					req.Body = body
					mw.ServeHTTP(httptest.NewRecorder(), req)
				}
			}()
		}
		wg.Wait()
		s := mw.Stats()
		if s.Requests != workers*each || s.Holds != int64(holds) || s.Decision.Count() != s.Holds {
			t.Fatalf("%T: stats %+v", p, s)
		}
		total := 0
		for _, n := range seen {
			total += n
		}
		if total+int(s.Challenged) != workers*each {
			t.Fatalf("%T: handler %d + challenged %d != %d", p, total, s.Challenged, workers*each)
		}
	}
}
