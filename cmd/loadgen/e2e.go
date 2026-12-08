package main

import (
	"bufio"
	"bytes"
	"fmt"
	"net/http"
	"net/netip"

	"saring/internal/httpmw"
	"saring/internal/model"
	"saring/internal/policy"
	"saring/internal/replay"
	"saring/internal/sim"
	"saring/internal/site"
)

/*
Cek end-to-end membandingkan siapa yang di-challenge di beberapa cara
memutar war yang sama. Masing-masing memisahkan satu sumber perbedaan:

	sim     cmd/war: simulator dengan policy model. Reaktif: bot yang kena
	        challenge merotasi session, manusia menjawab challenge.
	direct  trace sim.Allow diputar ulang langsung ke policy (tanpa HTTP),
	        status dari site mainan. Tidak reaktif.
	http    trace yang sama, tapi setiap request disusun jadi byte HTTP,
	        di-parse net/http, lewat middleware dan handler site, dengan jam
	        yang dipaku ke T trace. direct vs http menguji pemetaan HTTP.
	net     jendela trace dikirim lewat TCP sungguhan dengan jam dinding.
	        Dibandingkan dengan http di jendela yang sama, ini menguji efek
	        timing dan konkurensi.

"Di-challenge" berarti mendapat challenge pada Hold yang dikirim sebelum
kursi habis. Simulator tidak pernah men-challenge Hold sesudah habis (410
lebih dulu), sedangkan middleware memutuskan sebelum site, jadi Hold sesudah
habis disaring di sini supaya definisinya sama.
*/

func newModel(m *model.Model) sim.Policy { return policy.NewModel(m, m.Threshold()) }

// chSet memetakan session ke T Hold pertama yang di-challenge.
type chSet map[uint32]int64

func (s chSet) note(sid uint32, T int64) {
	if _, ok := s[sid]; !ok {
		s[sid] = T
	}
}

// before menyaring challenge yang terjadi sebelum kursi habis.
func (s chSet) before(soldOutAt int64, soldOut bool) map[uint32]struct{} {
	out := make(map[uint32]struct{}, len(s))
	for sid, T := range s {
		if !soldOut || T < soldOutAt {
			out[sid] = struct{}{}
		}
	}
	return out
}

type refResult struct {
	challenged chSet
	seatHolder map[uint32]struct{}
	site       *site.Site
}

func (r refResult) set() map[uint32]struct{} {
	at, sold := r.site.SoldOutAt()
	return r.challenged.before(at, sold)
}

// replayDirect memutar trace langsung ke policy dengan status dari site mainan.
func replayDirect(recs []replay.Record, p sim.Policy) refResult {
	st := site.New(1500, 20)
	res := refResult{challenged: chSet{}, seatHolder: map[uint32]struct{}{}, site: st}
	var c sim.Client
	for i := range recs {
		req := recs[i].Request(&c)
		var s sim.Status
		if p.Check(&req) && req.Route == sim.Hold {
			s = sim.Challenged
			res.challenged.note(req.Session, req.T)
		} else {
			s = st.Serve(&req)
		}
		if req.Route == sim.Hold && s == sim.OK {
			res.seatHolder[req.Session] = struct{}{}
		}
		p.Observe(&req, s)
	}
	return res
}

// recorder adalah ResponseWriter minimal untuk replay in-process.
type recorder struct {
	h    http.Header
	code int
}

func (r *recorder) Header() http.Header { return r.h }
func (r *recorder) Write(b []byte) (int, error) {
	if r.code == 0 {
		r.code = 200
	}
	return len(b), nil
}
func (r *recorder) WriteHeader(code int) {
	if r.code == 0 {
		r.code = code
	}
}

/*
replayHTTP memutar trace lewat net/http, middleware, dan handler site di
dalam proses, satu per satu, dengan jam middleware dan site sama dengan T
trace. Byte request-nya persis sama dengan yang dikirim lewat jaringan.
*/
func replayHTTP(recs []replay.Record, p sim.Policy) refResult {
	var T int64
	now := func() int64 { return T }
	st := site.New(1500, 20)
	mw := httpmw.New(st.Handler(now), p, httpmw.Options{
		Now:            now,
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
	})
	res := refResult{challenged: chSet{}, seatHolder: map[uint32]struct{}{}, site: st}
	var buf []byte
	rd := bytes.NewReader(nil)
	br := bufio.NewReader(rd)
	w := &recorder{h: http.Header{}}
	for i := range recs {
		r := &recs[i]
		T = r.T
		buf = replay.AppendHTTP(buf[:0], r)
		rd.Reset(buf)
		br.Reset(rd)
		req, err := http.ReadRequest(br)
		if err != nil {
			panic(err) // byte buatan sendiri; gagal parse berarti bug di AppendHTTP
		}
		req.RemoteAddr = "127.0.0.1:40000"
		clear(w.h)
		w.code = 0
		mw.ServeHTTP(w, req)
		if r.Route == sim.Hold {
			switch w.code {
			case http.StatusForbidden:
				res.challenged.note(r.Session, r.T)
			case http.StatusOK:
				res.seatHolder[r.Session] = struct{}{}
			}
		}
	}
	return res
}

// simWar menjalankan war seperti cmd/war dengan policy model.
func simWar(seed int64, m *model.Model) (map[uint32]struct{}, *sim.War, sim.Outcome) {
	w := sim.New(sim.DefaultConfig(seed))
	set := map[uint32]struct{}{}
	w.Trace = func(req *sim.Request, st sim.Status) {
		if req.Route == sim.Hold && st == sim.Challenged {
			set[req.Session] = struct{}{}
		}
	}
	o := w.Run(newModel(m))
	return set, w, o
}

// setStats meringkas satu himpunan session menurut label simulasi.
type setStats struct {
	Sessions int            `json:"sessions"`
	Humans   int            `json:"humans"`
	Bots     int            `json:"bots"`
	Families map[string]int `json:"families"`
}

func statsOf(set map[uint32]struct{}, w *sim.War) setStats {
	s := setStats{Sessions: len(set), Families: map[string]int{}}
	for sid := range set {
		info := w.Info(sid)
		s.Families[info.Family]++
		if info.Label == 0 {
			s.Humans++
		} else if info.Label == 1 {
			s.Bots++
		}
	}
	return s
}

type overlap struct {
	A       string  `json:"a"`
	B       string  `json:"b"`
	InA     int     `json:"in_a"`
	InB     int     `json:"in_b"`
	Both    int     `json:"both"`
	OnlyA   int     `json:"only_a"`
	OnlyB   int     `json:"only_b"`
	Jaccard float64 `json:"jaccard"`
	// Per label (dari war B): berapa session manusia/bot di B yang juga ada di A.
	BHumansInA string `json:"b_humans_in_a"`
	BBotsInA   string `json:"b_bots_in_a"`
}

func compare(aName string, a map[uint32]struct{}, bName string, b map[uint32]struct{}, wb *sim.War) overlap {
	o := overlap{A: aName, B: bName, InA: len(a), InB: len(b)}
	var hb, hBoth, bb, bBoth int
	for sid := range b {
		_, in := a[sid]
		if in {
			o.Both++
		}
		switch wb.Info(sid).Label {
		case 0:
			hb++
			if in {
				hBoth++
			}
		case 1:
			bb++
			if in {
				bBoth++
			}
		}
	}
	o.OnlyA, o.OnlyB = len(a)-o.Both, len(b)-o.Both
	if u := len(a) + len(b) - o.Both; u > 0 {
		o.Jaccard = float64(o.Both) / float64(u)
	}
	o.BHumansInA = frac(hBoth, hb)
	o.BBotsInA = frac(bBoth, bb)
	return o
}

func frac(a, b int) string { return fmt.Sprintf("%d/%d", a, b) }

// seats menghitung pemegang kursi per label.
func seats(holders map[uint32]struct{}, w *sim.War) map[string]int {
	out := map[string]int{"human": 0, "bot": 0}
	for sid := range holders {
		if w.Info(sid).Label == 0 {
			out["human"]++
		} else {
			out["bot"]++
		}
	}
	return out
}

type windowReport struct {
	From      int64           `json:"from_ms"`
	To        int64           `json:"to_ms"`
	Schedule  replay.Schedule `json:"schedule"`
	Requests  int             `json:"requests"`
	Timed     timedResult     `json:"timed"`
	SiteSold  bool            `json:"site_sold_out"`
	SiteAt    int64           `json:"site_sold_out_at_ms"`
	Exact     setStats        `json:"http_exact_clock"`
	Network   setStats        `json:"network_real_clock"`
	Timing    overlap         `json:"timing_check"`
	VsSim     overlap         `json:"vs_sim"`
	Decisions any             `json:"decision_ns"`
}

// timedReport untuk mode timed: jaringan vs replay in-process di jendela yang sama.
func timedReport(r timedResult, d debugInfo, ref refResult, tr trace) windowReport {
	net := r.challenged.before(d.Site.SoldOutAt, d.Site.SoldOut)
	exact := ref.set()
	return windowReport{
		Requests: r.Requests, Timed: r, SiteSold: d.Site.SoldOut, SiteAt: d.Site.SoldOutAt,
		Exact: statsOf(exact, tr.war), Network: statsOf(net, tr.war),
		Timing:    compare("http_exact_clock", exact, "network_real_clock", net, tr.war),
		Decisions: d.DecisionNs,
	}
}
