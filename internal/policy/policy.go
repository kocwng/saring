/*
Package policy berisi titik keputusan yang dipasang di depan endpoint Hold:
baseline berbasis rule, policy berbasis model, dan Snapshot yang hanya
merekam feature untuk data training.

Semua policy di sini memakai features.Tracker yang sama bentuknya: Check
membaca feature untuk request yang sedang diputuskan, Observe memperbarui
state sesudah server menjawab. Session yang sudah lulus challenge disimpan
sebagai bit di state session Tracker, jadi ikut terbatas oleh eviction.
*/
package policy

import (
	"math"
	"sync"
	"sync/atomic"

	"saring/internal/features"
	"saring/internal/sim"
)

// Scorer mengembalikan probabilitas bot (0..1) untuk satu vektor feature.
type Scorer interface {
	Predict(x *[features.N]float64) float64
}

/*
Buffer vektor untuk Model dan Snapshot. Pointer yang dikirim lewat interface
atau func value selalu escape ke heap, jadi vektor diambil dari pool supaya
Check tetap tanpa alokasi dan aman dipanggil dari banyak goroutine.
*/
var vecPool = sync.Pool{New: func() any { return new([features.N]float64) }}

// Rule adalah satu aturan di baseline.
type Rule uint8

const (
	RuleUA         Rule = iota // ua_script atau ua_headless
	RuleHeaders                // odd_headers
	RuleDatacenter             // asn_datacenter
	RuleBurst                  // req_5s > 15
	RuleFastSeats              // since_seats < 1000 ms
	NumRules
)

var ruleNames = [NumRules]string{"ua_script_or_headless", "odd_headers", "asn_datacenter", "req_5s_gt_15", "since_seats_lt_1s"}

func (r Rule) String() string { return ruleNames[r] }

// Mask rule. AllRules adalah baseline lebar, StrongRules hanya sinyal yang
// hampir tidak pernah dimiliki browser manusia: UA script/headless dan urutan
// header yang janggal.
const (
	AllRules    uint8 = 1<<NumRules - 1
	StrongRules uint8 = 1<<RuleUA | 1<<RuleHeaders
)

// batas since_seats dalam skala feature (log1p ms).
var fastSeatsLog = math.Log1p(1000)

/*
Fire mengembalikan bitmask rule yang menyala untuk vektor x (bit ke-i untuk
Rule i). since_seats yang NaN (belum pernah membuka Seats) tidak menyalakan
RuleFastSeats, sesuai bunyi rule-nya.
*/
func Fire(x *[features.N]float64) uint8 {
	var m uint8
	if x[features.UAScript] == 1 || x[features.UAHeadless] == 1 {
		m |= 1 << RuleUA
	}
	if x[features.OddHeaders] == 1 {
		m |= 1 << RuleHeaders
	}
	if x[features.ASNDatacenter] == 1 {
		m |= 1 << RuleDatacenter
	}
	if x[features.Req5s] > 15 {
		m |= 1 << RuleBurst
	}
	if x[features.SinceSeatsLog] < fastSeatsLog {
		m |= 1 << RuleFastSeats
	}
	return m
}

/*
Rules adalah baseline: challenge Hold dari session yang belum verified kalau
salah satu rule di Mask menyala. Setiap Hold yang di-challenge menambah counter
semua rule yang menyala (bisa lebih dari satu) dan satu ke total.
*/
type Rules struct {
	Tracker *features.Tracker
	Mask    uint8

	fired [NumRules]atomic.Int64
	total atomic.Int64
}

// NewRules membuat baseline lebar (semua rule) dengan Tracker baru.
func NewRules() *Rules { return &Rules{Tracker: features.NewTracker(), Mask: AllRules} }

// NewStrongRules membuat baseline yang hanya memakai StrongRules.
func NewStrongRules() *Rules { return &Rules{Tracker: features.NewTracker(), Mask: StrongRules} }

func (r *Rules) Check(req *sim.Request) bool {
	if req.Route != sim.Hold || r.Tracker.Verified(req) {
		return false
	}
	var x [features.N]float64
	r.Tracker.Vector(req, &x)
	m := Fire(&x) & r.Mask
	if m == 0 {
		return false
	}
	for i := range NumRules {
		if m&(1<<i) != 0 {
			r.fired[i].Add(1)
		}
	}
	r.total.Add(1)
	return true
}

func (r *Rules) Observe(req *sim.Request, st sim.Status) { r.Tracker.Observe(req, st) }

// Fired mengembalikan jumlah Hold yang di-challenge per rule dan totalnya.
func (r *Rules) Fired() (perRule [NumRules]int64, total int64) {
	for i := range perRule {
		perRule[i] = r.fired[i].Load()
	}
	return perRule, r.total.Load()
}

/*
Model men-challenge Hold dari session yang belum verified kalau probabilitas
dari Scorer >= Threshold, atau kalau salah satu rule di Rules menyala (mode
hybrid; 0 berarti model saja). OnScore (opsional) dipanggil untuk setiap Hold
yang dinilai; x hanya valid selama callback berjalan, salin kalau perlu
disimpan. Session yang sudah verified tidak dinilai sama sekali.
*/
type Model struct {
	Tracker   *features.Tracker
	Scorer    Scorer
	Threshold float64
	Rules     uint8
	OnScore   func(req *sim.Request, x *[features.N]float64, p float64)

	scored, challenged, byRules atomic.Int64
}

// NewModel membuat policy model dengan Tracker baru.
func NewModel(s Scorer, threshold float64) *Model {
	return &Model{Tracker: features.NewTracker(), Scorer: s, Threshold: threshold}
}

// NewHybrid membuat policy StrongRules OR model.
func NewHybrid(s Scorer, threshold float64) *Model {
	m := NewModel(s, threshold)
	m.Rules = StrongRules
	return m
}

func (m *Model) Check(req *sim.Request) bool {
	if req.Route != sim.Hold || m.Tracker.Verified(req) {
		return false
	}
	x := vecPool.Get().(*[features.N]float64)
	m.Tracker.Vector(req, x)
	p := m.Scorer.Predict(x)
	if m.OnScore != nil {
		m.OnScore(req, x, p)
	}
	hard := m.Rules != 0 && Fire(x)&m.Rules != 0
	vecPool.Put(x)
	m.scored.Add(1)
	if hard {
		m.byRules.Add(1)
	}
	if hard || p >= m.Threshold {
		m.challenged.Add(1)
		return true
	}
	return false
}

func (m *Model) Observe(req *sim.Request, st sim.Status) { m.Tracker.Observe(req, st) }

// Counts mengembalikan jumlah Hold yang dinilai dan yang di-challenge.
func (m *Model) Counts() (scored, challenged int64) {
	return m.scored.Load(), m.challenged.Load()
}

// ByRules mengembalikan jumlah Hold yang dinilai dengan Rules menyala.
func (m *Model) ByRules() int64 { return m.byRules.Load() }

/*
Snapshot tidak pernah men-challenge. Ia memanggil OnHold dengan vektor feature
pada Hold, persis vektor yang akan dilihat Model di titik yang sama. Defaultnya
hanya Hold pertama setiap session (holds == 0); dengan Every, setiap Hold
direkam, karena Model juga menilai setiap Hold. Dipakai generator data
training. x hanya valid selama callback berjalan.
*/
type Snapshot struct {
	Tracker *features.Tracker
	Every   bool
	OnHold  func(req *sim.Request, x *[features.N]float64)
}

// NewSnapshot membuat Snapshot (Hold pertama saja) dengan Tracker baru.
func NewSnapshot(fn func(req *sim.Request, x *[features.N]float64)) *Snapshot {
	return &Snapshot{Tracker: features.NewTracker(), OnHold: fn}
}

func (s *Snapshot) Check(req *sim.Request) bool {
	if req.Route != sim.Hold || s.OnHold == nil {
		return false
	}
	x := vecPool.Get().(*[features.N]float64)
	s.Tracker.Vector(req, x)
	if s.Every || x[features.Holds] == 0 {
		s.OnHold(req, x)
	}
	vecPool.Put(x)
	return false
}

func (s *Snapshot) Observe(req *sim.Request, st sim.Status) { s.Tracker.Observe(req, st) }

var (
	_ sim.Policy = (*Rules)(nil)
	_ sim.Policy = (*Model)(nil)
	_ sim.Policy = (*Snapshot)(nil)
)
