package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"saring/internal/replay"
	"saring/internal/sim"
)

// latency dalam mikrodetik.
type latency struct {
	P50  float64 `json:"p50"`
	P99  float64 `json:"p99"`
	P999 float64 `json:"p999"`
	Max  float64 `json:"max"`
}

func latencyOf(ns []int64) latency {
	if len(ns) == 0 {
		return latency{}
	}
	slices.Sort(ns)
	q := func(p float64) float64 { return float64(ns[int(p*float64(len(ns)-1))]) / 1000 }
	return latency{P50: q(0.5), P99: q(0.99), P999: q(0.999), Max: q(1)}
}

type thrResult struct {
	Requests  int            `json:"requests"`
	Seconds   float64        `json:"seconds"`
	RPS       float64        `json:"rps"`
	LatencyUs latency        `json:"latency_us"`
	Errors    int64          `json:"errors"`
	Codes     map[string]int `json:"codes"`
}

type codeCount [600]int

func (c *codeCount) add(o *codeCount) {
	for i := range c {
		c[i] += o[i]
	}
}

func (c *codeCount) toMap() map[string]int {
	m := map[string]int{}
	for i, n := range c {
		if n > 0 {
			m[strconv.Itoa(i)] = n
		}
	}
	return m
}

/*
runThroughput mengirim recs secepat mungkin lewat conns koneksi. Worker
mengambil indeks berikutnya dari satu counter atomik, jadi urutan global
trace kira-kira terjaga, tapi waktu aslinya diabaikan. Latency diukur dari
sebelum request ditulis sampai body response selesai dibaca.
*/
func runThroughput(addr string, recs []replay.Record, conns int) (thrResult, error) {
	var next, errs atomic.Int64
	lat := make([]int64, len(recs))
	codes := make([]codeCount, conns)
	clients := make([]*conn, conns)
	for i := range clients {
		c, err := dial(addr)
		if err != nil {
			return thrResult{}, err
		}
		clients[i] = c
	}
	var wg sync.WaitGroup
	start := time.Now()
	for w := range conns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := clients[w]
			defer c.Close()
			for {
				i := next.Add(1) - 1
				if i >= int64(len(recs)) {
					return
				}
				t0 := time.Now()
				code, err := c.do(&recs[i])
				lat[i] = time.Since(t0).Nanoseconds()
				if err != nil {
					errs.Add(1)
					continue
				}
				codes[w][code]++
			}
		}()
	}
	wg.Wait()
	el := time.Since(start).Seconds()
	var all codeCount
	for i := range codes {
		all.add(&codes[i])
	}
	return thrResult{
		Requests: len(recs), Seconds: el, RPS: float64(len(recs)) / el,
		LatencyUs: latencyOf(lat), Errors: errs.Load(), Codes: all.toMap(),
	}, nil
}

type timedResult struct {
	Requests  int            `json:"requests"`
	Seconds   float64        `json:"seconds"`
	LateSimMs latency        `json:"lateness_sim_ms"` // keterlambatan kirim, dalam ms waktu simulasi
	LatencyUs latency        `json:"latency_us"`
	Errors    int64          `json:"errors"`
	Codes     map[string]int `json:"codes"`

	challenged chSet // session -> T Hold pertama yang dijawab 403
}

/*
runTimed memutar recs sesuai waktu aslinya, dipadatkan menurut sched. Jam
site dibaca dulu lewat /debug/saring (titik tengah round trip), lalu request
dengan waktu T dikirim pada jam dinding yang membuat T site sama dengan T
trace. Site harus memakai sched yang sama. Session dibagi ke
worker menurut hash, dan tiap worker mengirim session-nya berurutan, jadi
urutan di dalam satu session terjaga persis; antar session, urutannya
mengikuti jadwal sejauh jam dan scheduler mengizinkan.
*/
func runTimed(ctx context.Context, addr string, recs []replay.Record, sched replay.Schedule, conns int) (timedResult, error) {
	if len(recs) == 0 {
		return timedResult{}, fmt.Errorf("jendela kosong")
	}
	t0 := time.Now()
	d, err := fetchDebug(addr)
	if err != nil {
		return timedResult{}, err
	}
	mid := t0.Add(time.Since(t0) / 2)
	at := func(T int64) time.Time { return mid.Add(sched.Wall(d.T, T)) }
	if wait := time.Until(at(recs[0].T)); wait < 200*time.Millisecond {
		return timedResult{}, fmt.Errorf("site sudah di T=%d, jendela mulai T=%d: perbesar -open site", d.T, recs[0].T)
	}

	parts := make([][]int, conns)
	for i := range recs {
		w := int((recs[i].Session * 0x9E3779B1) >> 16 % uint32(conns))
		parts[w] = append(parts[w], i)
	}
	late := make([]int64, len(recs))
	lat := make([]int64, len(recs))
	codes := make([]codeCount, conns)
	chall := make([]map[uint32]int64, conns)
	var errs atomic.Int64
	var wg sync.WaitGroup
	start := time.Now()
	for w := range conns {
		chall[w] = map[uint32]int64{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := dial(addr)
			if err != nil {
				errs.Add(int64(len(parts[w])))
				return
			}
			defer c.Close()
			for _, i := range parts[w] {
				if ctx.Err() != nil {
					return
				}
				r := &recs[i]
				target := at(r.T)
				if dt := time.Until(target); dt > 0 {
					time.Sleep(dt)
				}
				ts := time.Now()
				late[i] = int64(float64(ts.Sub(target)) * sched.SpeedAt(r.T))
				code, err := c.do(r)
				lat[i] = time.Since(ts).Nanoseconds()
				if err != nil {
					errs.Add(1)
					continue
				}
				codes[w][code]++
				if r.Route == sim.Hold && code == http.StatusForbidden {
					if _, ok := chall[w][r.Session]; !ok {
						chall[w][r.Session] = r.T
					}
				}
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return timedResult{}, err
	}
	res := timedResult{Requests: len(recs), Seconds: time.Since(start).Seconds(), Errors: errs.Load(), challenged: chSet{}}
	var all codeCount
	for w := range conns {
		all.add(&codes[w])
		for s, t := range chall[w] {
			res.challenged[s] = t
		}
	}
	res.Codes = all.toMap()
	lt := latencyOf(late)
	// lateness dihitung dalam ns lalu dibagi 1000 oleh latencyOf; ubah ke ms.
	res.LateSimMs = latency{P50: lt.P50 / 1000, P99: lt.P99 / 1000, P999: lt.P999 / 1000, Max: lt.Max / 1000}
	res.LatencyUs = latencyOf(lat)
	return res, nil
}

// debugInfo adalah isi GET /debug/saring dari cmd/site.
type debugInfo struct {
	T      int64  `json:"t"`
	Policy string `json:"policy"`
	Site   struct {
		Remaining int   `json:"remaining"`
		SoldOut   bool  `json:"sold_out"`
		SoldOutAt int64 `json:"sold_out_at"`
	} `json:"site"`
	Middleware map[string]int64 `json:"middleware,omitempty"`
	DecisionNs map[string]int64 `json:"decision_ns,omitempty"`
}

var debugClient = &http.Client{Timeout: 5 * time.Second}

func fetchDebug(addr string) (debugInfo, error) {
	var d debugInfo
	resp, err := debugClient.Get("http://" + addr + "/debug/saring")
	if err != nil {
		return d, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return d, fmt.Errorf("/debug/saring: %s", resp.Status)
	}
	return d, json.NewDecoder(resp.Body).Decode(&d)
}

// siteProc adalah cmd/site yang dijalankan loadgen sebagai proses anak.
type siteProc struct {
	cmd  *exec.Cmd
	addr string
	out  *bytes.Buffer
	done chan error
}

/*
startSite menjalankan binary site di port bebas dan menunggu sampai
/debug/saring menjawab. Proses anak ikut dihentikan (SIGTERM, lalu kill
sesudah 5 detik) kalau ctx batal, misalnya karena Ctrl-C.
*/
func startSite(ctx context.Context, bin string, args ...string) (*siteProc, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	addr := ln.Addr().String()
	ln.Close()

	cmd := exec.CommandContext(ctx, bin, append([]string{"-addr", addr}, args...)...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	out := &bytes.Buffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &siteProc{cmd: cmd, addr: addr, out: out, done: make(chan error, 1)}
	go func() { p.done <- cmd.Wait() }()

	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := fetchDebug(addr); err == nil {
			return p, nil
		}
		select {
		case err := <-p.done:
			return nil, fmt.Errorf("site berhenti: %v\n%s", err, out)
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			p.stop()
			return nil, fmt.Errorf("site tidak siap dalam 15 s\n%s", out)
		}
	}
}

func (p *siteProc) stop() {
	p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		p.cmd.Process.Kill()
		<-p.done
	}
}
