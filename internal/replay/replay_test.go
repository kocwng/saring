package replay_test

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"net/netip"
	"testing"
	"time"

	"saring/internal/httpmw"
	"saring/internal/replay"
	"saring/internal/sim"
)

func TestSchedule(t *testing.T) {
	s := replay.Schedule{Fast: 20, Until: -60_000, Slow: 3}
	if got := s.Wall(-660_000, -60_000); got != 30*time.Second {
		t.Fatalf("Wall bagian cepat %v", got)
	}
	if got := s.Wall(-60_000, 30_000); got != 30*time.Second {
		t.Fatalf("Wall bagian lambat %v", got)
	}
	for _, T0 := range []int64{-700_000, -61_000, -60_000, 5_000} {
		for _, T1 := range []int64{-650_000, -60_001, -59_000, 0, 29_999} {
			if T1 < T0 {
				continue
			}
			if got := s.Advance(T0, s.Wall(T0, T1)); got < T1-1 || got > T1 {
				t.Errorf("Advance(%d, Wall(%d,%d)) = %d", T0, T0, T1, got)
			}
		}
	}
	if u := (replay.Schedule{Fast: 2}); u.Wall(0, 1000) != 500*time.Millisecond || u.SpeedAt(1e9) != 2 {
		t.Fatalf("Slow nol harus sama dengan Fast")
	}
}

// spy merekam salinan request yang dilihat middleware.
type spy struct {
	req    sim.Request
	client sim.Client
}

func (s *spy) Check(r *sim.Request) bool {
	s.req, s.client = *r, *r.Client
	s.req.Client = nil
	return false
}
func (s *spy) Observe(*sim.Request, sim.Status) {}

// Record -> byte HTTP -> net/http -> middleware harus kembali ke request yang sama.
func TestRoundTripThroughMiddleware(t *testing.T) {
	p := &spy{}
	var now int64
	mw := httpmw.New(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body) }), p,
		httpmw.Options{Now: func() int64 { return now }, TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}})
	n := 0
	for route := sim.Landing; route <= sim.Challenge; route++ {
		for ua := sim.Chrome; ua <= sim.GoHTTP; ua++ {
			for asn := sim.Residential; asn <= sim.Datacenter; asn++ {
				for flags := uint8(0); flags < 8; flags++ {
					rec := replay.Record{
						T: int64(n) * 7, Session: uint32(n)*2654435761 + 1, IP: uint32(n) * 40503,
						Route: route, UA: ua, ASN: asn, Flags: flags,
					}
					switch route {
					case sim.Beacon:
						rec.Mouse, rec.Keys, rec.Touch = uint16(n%300), uint16(n%7), uint16(n%11)
					case sim.Hold:
						rec.Section = int16(n % 20)
					}
					n++
					req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(replay.AppendHTTP(nil, &rec))))
					if err != nil {
						t.Fatal(err)
					}
					req.RemoteAddr = "127.0.0.1:1"
					now = rec.T
					mw.ServeHTTP(&nopWriter{h: http.Header{}}, req)

					var c sim.Client
					want := rec.Request(&c)
					want.Client = nil
					if route != sim.Hold {
						want.Section = 0
					}
					if route != sim.Challenge {
						want.Solved = false // flag solved hanya dikirim di body Challenge
					}
					if p.req != want || p.client != c {
						t.Fatalf("record %+v\nmiddleware melihat %+v %+v\nmau %+v %+v", rec, p.req, p.client, want, c)
					}
				}
			}
		}
	}
}

type nopWriter struct{ h http.Header }

func (w *nopWriter) Header() http.Header         { return w.h }
func (w *nopWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *nopWriter) WriteHeader(int)             {}
