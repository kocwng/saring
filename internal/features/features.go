/*
Package features menghitung feature per request secara online untuk deteksi
bot calo. Setiap session punya state kecil berukuran tetap, jadi biaya per
request O(1) dan tidak ada alokasi di jalur panas.

Urutan feature di Names sama dengan urutan kolom CSV training dan urutan input
model. Mengubah urutan berarti melatih ulang model.

Aturan waktu: Observe dipanggil SESUDAH server menjawab sebuah request,
sedangkan Vector dipanggil untuk request yang sedang diputuskan (sebelum
Observe request itu). Jadi Vector melihat semua request SEBELUMNYA dari
session tersebut, ditambah waktu request saat ini untuk feature yang memang
bergantung pada T (duration_s, since_seats_log, req_5s, hold_after_open_log).

Sebuah session baru dianggap ada sejak request pertamanya masuk Observe.
Vector untuk session yang belum pernah terlihat (atau sudah idle lebih dari
IdleTTL) memperlakukannya sebagai session tanpa riwayat, dengan request saat
ini sebagai request pertamanya.
*/
package features

import (
	"math"
	"sync"
	"unsafe"

	"saring/internal/sim"
)

// N adalah jumlah feature.
const N = 26

// Index tiap feature di dalam vektor.
const (
	Pages = iota
	AssetsPerPage
	BeaconsPerS
	MousePerS
	KeysPerS
	TouchPerS
	GapMinLog
	GapLogMean
	GapLogStd
	FastGapFrac
	DurationS
	FirstSeenS
	SinceSeatsLog
	SeatsViews
	Holds
	Conflicts
	DupFrac
	Req5s
	ASNDatacenter
	ASNMobile
	UAScript
	UAHeadless
	NoAcceptLanguage
	OddHeaders
	SubnetSessions60s
	HoldAfterOpenLog
)

// Names adalah nama feature sesuai urutan kolom CSV.
var Names = [...]string{
	"pages",
	"assets_per_page",
	"beacons_per_s",
	"mouse_per_s",
	"keys_per_s",
	"touch_per_s",
	"gap_min_log",
	"gap_log_mean",
	"gap_log_std",
	"fast_gap_frac",
	"duration_s",
	"first_seen_s",
	"since_seats_log",
	"seats_views",
	"holds",
	"conflicts",
	"dup_frac",
	"req_5s",
	"asn_datacenter",
	"asn_mobile",
	"ua_script",
	"ua_headless",
	"no_accept_language",
	"odd_headers",
	"subnet_sessions_60s",
	"hold_after_open_log",
}

// Gagal compile kalau jumlah nama tidak sama dengan N.
var _ [N]struct{} = [len(Names)]struct{}{}

const (
	// IdleTTL: session yang tidak mengirim request selama ini dianggap hilang.
	IdleTTL int64 = 10 * 60 * 1000
	// SweepEvery: jarak minimum (waktu request) antar sweep di satu shard.
	SweepEvery int64 = 30 * 1000
	// FastGap: gap di bawah nilai ini dihitung sebagai gap cepat.
	FastGap int64 = 200
	// DupWindow: main request yang mengulang route sebelumnya dalam jendela ini dihitung duplikat.
	DupWindow int64 = 700
	// SubnetBucket: lebar satu bucket counter subnet. Dua bucket membentuk jendela 60 s.
	SubnetBucket int64 = 30 * 1000

	shardCount = 64
	freeCap    = 256 // batas free list per shard supaya memori tetap terbatas
)

// slot adalah satu detik di ring buffer req_5s.
type slot struct {
	sec int64
	n   uint32
}

/*
session adalah state satu session. Ukurannya tetap dan tidak berisi slice,
jadi bisa didaur ulang lewat free list tanpa alokasi baru.
*/
type session struct {
	first, last int64 // T request pertama dan terakhir (semua route)
	lastMain    int64 // T main request terakhir
	lastSeats   int64 // T Seats terakhir, valid kalau hasSeats

	gapMin          int64
	gapMean, gapM2  float64 // Welford atas log1p(gap ms)
	gapN, fastGaps  uint32
	pages, views    uint32 // main request, page view (Landing+Event+Seats)
	assets, beacons uint32
	mouse, keys     uint32
	touch, seats    uint32
	holds, conflict uint32
	dups            uint32

	ring      [5]slot
	lastRoute sim.Route
	hasSeats  bool
	verified  bool
}

type shardState struct {
	mu        sync.Mutex
	m         map[uint32]*session
	free      []*session
	nextSweep int64
}

// Padding supaya dua shard tidak berbagi cache line (128 byte di Apple M, 64 di x86).
type shard struct {
	shardState
	_ [128 - unsafe.Sizeof(shardState{})%128]byte
}

// subnetCount menghitung session baru dari satu /24 dalam dua bucket 30 s.
type subnetCount struct {
	bucket    int64 // indeks bucket terakhir yang diisi
	cur, prev uint32
}

type subnetState struct {
	mu        sync.Mutex
	m         map[uint32]subnetCount
	nextSweep int64
}

type subnetShard struct {
	subnetState
	_ [128 - unsafe.Sizeof(subnetState{})%128]byte
}

/*
Tracker menyimpan state per session dan counter per subnet. Aman dipakai dari
banyak goroutine: session dibagi ke 64 shard, masing-masing dengan mutex
sendiri, begitu juga counter subnet. Lock session dan lock subnet tidak pernah
dipegang bersamaan, jadi tidak ada urutan lock yang bisa deadlock.

Eviction memakai T dari request, bukan jam dinding, supaya simulator tetap
deterministik. Session yang idle lebih dari IdleTTL diperlakukan sebagai baru
walaupun belum tersapu, jadi hasilnya tidak bergantung pada kapan sweep jalan.
*/
type Tracker struct {
	shards  [shardCount]shard
	subnets [shardCount]subnetShard
}

// NewTracker membuat Tracker kosong.
func NewTracker() *Tracker {
	t := &Tracker{}
	for i := range t.shards {
		t.shards[i].m = make(map[uint32]*session)
		t.shards[i].nextSweep = math.MinInt64
		t.subnets[i].m = make(map[uint32]subnetCount)
		t.subnets[i].nextSweep = math.MinInt64
	}
	return t
}

// hash Fibonacci supaya id berurutan maupun id acak dari cookie tersebar rata.
func shardOf(id uint32) uint32 { return (id * 0x9E3779B1) >> 26 }

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// live mengembalikan state session kalau masih hidup pada waktu now.
func (sh *shard) live(id uint32, now int64) *session {
	s := sh.m[id]
	if s == nil || now-s.last > IdleTTL {
		return nil
	}
	return s
}

/*
Observe mencatat request yang sudah dijawab server dengan status st. Request
pertama sebuah session (atau request pertama sesudah idle > IdleTTL) membuat
state baru dan menambah counter session baru di subnet-nya.
*/
func (t *Tracker) Observe(req *sim.Request, st sim.Status) {
	sh := &t.shards[shardOf(req.Session)]
	sh.mu.Lock()
	s := sh.m[req.Session]
	isNew := s == nil || req.T-s.last > IdleTTL
	if isNew {
		if s == nil {
			if n := len(sh.free); n > 0 {
				s = sh.free[n-1]
				sh.free = sh.free[:n-1]
			} else {
				s = new(session)
			}
			sh.m[req.Session] = s
		}
		*s = session{first: req.T, last: req.T}
	}
	s.observe(req, st)
	if req.T >= sh.nextSweep {
		sh.sweep(req.T)
	}
	sh.mu.Unlock()

	if isNew {
		t.subnetAdd(req.Client.Subnet(), req.T)
	}
}

func (s *session) observe(req *sim.Request, st sim.Status) {
	T := req.T
	if T > s.last {
		s.last = T
	}
	s.ringAdd(T)

	switch req.Route {
	case sim.Asset:
		s.assets++
	case sim.Beacon:
		s.beacons++
		s.mouse += uint32(req.Mouse)
		s.keys += uint32(req.Keys)
		s.touch += uint32(req.Touch)
	}

	if req.Route.Main() {
		if s.pages > 0 {
			gap := max(T-s.lastMain, 0)
			s.addGap(gap)
			if req.Route == s.lastRoute && gap <= DupWindow {
				s.dups++
			}
		}
		s.pages++
		s.lastMain = T
		s.lastRoute = req.Route

		switch req.Route {
		case sim.Landing, sim.Event:
			s.views++
		case sim.Seats:
			s.views++
			s.seats++
			s.lastSeats = T
			s.hasSeats = true
		case sim.Hold:
			s.holds++
		case sim.Challenge:
			if req.Solved && st == sim.OK {
				s.verified = true
			}
		}
	}
	if st == sim.Conflict {
		s.conflict++
	}
}

func (s *session) addGap(gap int64) {
	if s.gapN == 0 || gap < s.gapMin {
		s.gapMin = gap
	}
	if gap < FastGap {
		s.fastGaps++
	}
	v := math.Log1p(float64(gap))
	s.gapN++
	d := v - s.gapMean
	s.gapMean += d / float64(s.gapN)
	s.gapM2 += d * (v - s.gapMean)
}

/*
ringAdd menambah satu request ke detik floor(T/1000). Request telat yang
slot-nya sudah dipakai detik lebih baru diabaikan.
*/
func (s *session) ringAdd(T int64) {
	sec := floorDiv(T, 1000)
	sl := &s.ring[int(((sec%5)+5)%5)]
	switch {
	case sl.n == 0 || sl.sec < sec:
		*sl = slot{sec: sec}
	case sl.sec > sec:
		return
	}
	sl.n++
}

// ringSum menjumlah request di detik [cur-4, cur].
func (s *session) ringSum(T int64) uint32 {
	cur := floorDiv(T, 1000)
	var n uint32
	for _, sl := range s.ring {
		if sl.n != 0 && sl.sec <= cur && sl.sec >= cur-4 {
			n += sl.n
		}
	}
	return n
}

func (sh *shard) sweep(now int64) {
	for id, s := range sh.m {
		if now-s.last > IdleTTL {
			delete(sh.m, id)
			if len(sh.free) < freeCap {
				sh.free = append(sh.free, s)
			}
		}
	}
	sh.nextSweep = now + SweepEvery
}

/*
Vector mengisi dst dengan feature untuk req, request yang sedang diputuskan.
Tidak mengubah state dan tidak mengalokasi. req.Client tidak boleh nil.
*/
func (t *Tracker) Vector(req *sim.Request, dst *[N]float64) {
	T := req.T
	sh := &t.shards[shardOf(req.Session)]
	sh.mu.Lock()
	s := sh.live(req.Session, T)
	known := s != nil
	if known {
		s.fill(T, dst)
	}
	sh.mu.Unlock()
	if !known {
		fillEmpty(T, dst)
	}

	c := req.Client
	dst[ASNDatacenter] = b2f(c.ASN == sim.Datacenter)
	dst[ASNMobile] = b2f(c.ASN == sim.Mobile)
	dst[UAScript] = b2f(c.UA.Script())
	dst[UAHeadless] = b2f(c.UA == sim.HeadlessChrome)
	dst[NoAcceptLanguage] = b2f(!c.AcceptLanguage)
	dst[OddHeaders] = b2f(!c.BrowserHeaders)

	n := t.subnetCount(c.Subnet(), T)
	if !known {
		n++ // session ini sendiri akan terdaftar sebagai baru saat Observe
	}
	dst[SubnetSessions60s] = float64(n)
	dst[HoldAfterOpenLog] = math.Log1p(float64(max(T, 0)))
}

func (s *session) fill(T int64, dst *[N]float64) {
	nan := math.NaN()
	dur := float64(max(T-s.first, 0)) / 1000
	per := dur + 1

	dst[Pages] = float64(s.pages)
	dst[AssetsPerPage] = float64(s.assets) / float64(max(s.views, 1))
	dst[BeaconsPerS] = float64(s.beacons) / per
	dst[MousePerS] = float64(s.mouse) / per
	dst[KeysPerS] = float64(s.keys) / per
	dst[TouchPerS] = float64(s.touch) / per

	if s.gapN == 0 {
		dst[GapMinLog], dst[GapLogMean], dst[GapLogStd], dst[FastGapFrac] = nan, nan, nan, nan
	} else {
		dst[GapMinLog] = math.Log1p(float64(s.gapMin))
		dst[GapLogMean] = s.gapMean
		dst[GapLogStd] = nan
		if s.gapN >= 2 {
			dst[GapLogStd] = math.Sqrt(max(s.gapM2, 0) / float64(s.gapN-1))
		}
		dst[FastGapFrac] = float64(s.fastGaps) / float64(s.gapN)
	}

	dst[DurationS] = dur
	dst[FirstSeenS] = float64(s.first) / 1000
	dst[SinceSeatsLog] = nan
	if s.hasSeats {
		dst[SinceSeatsLog] = math.Log1p(float64(max(T-s.lastSeats, 0)))
	}
	dst[SeatsViews] = float64(s.seats)
	dst[Holds] = float64(s.holds)
	dst[Conflicts] = float64(s.conflict)
	dst[DupFrac] = nan
	if s.pages > 0 {
		dst[DupFrac] = float64(s.dups) / float64(s.pages)
	}
	dst[Req5s] = float64(s.ringSum(T) + 1)
}

// fillEmpty: session tanpa riwayat, request saat ini adalah request pertamanya.
func fillEmpty(T int64, dst *[N]float64) {
	nan := math.NaN()
	for i := Pages; i <= TouchPerS; i++ {
		dst[i] = 0
	}
	dst[GapMinLog], dst[GapLogMean], dst[GapLogStd], dst[FastGapFrac] = nan, nan, nan, nan
	dst[DurationS] = 0
	dst[FirstSeenS] = float64(T) / 1000
	dst[SinceSeatsLog] = nan
	dst[SeatsViews], dst[Holds], dst[Conflicts] = 0, 0, 0
	dst[DupFrac] = nan
	dst[Req5s] = 1
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

/*
subnetAdd mencatat satu session baru dari subnet pada waktu T. Bucket lama
digeser: kalau T masuk bucket berikutnya, cur menjadi prev; kalau lebih jauh
lagi, keduanya kosong. Request telat yang jatuh di bucket sebelumnya masuk ke
prev supaya tetap terhitung.
*/
func (t *Tracker) subnetAdd(subnet uint32, T int64) {
	ss := &t.subnets[shardOf(subnet)]
	b := floorDiv(T, SubnetBucket)
	ss.mu.Lock()
	c := ss.m[subnet]
	switch {
	case c.cur == 0 && c.prev == 0:
		c = subnetCount{bucket: b, cur: 1}
	case b == c.bucket:
		c.cur++
	case b == c.bucket+1:
		c = subnetCount{bucket: b, cur: 1, prev: c.cur}
	case b > c.bucket+1:
		c = subnetCount{bucket: b, cur: 1}
	case b == c.bucket-1:
		c.prev++
	}
	ss.m[subnet] = c
	if T >= ss.nextSweep {
		for k, v := range ss.m {
			if b > v.bucket+1 {
				delete(ss.m, k)
			}
		}
		ss.nextSweep = T + SweepEvery
	}
	ss.mu.Unlock()
}

// subnetCount: session baru dari subnet di bucket T dan bucket sebelumnya.
func (t *Tracker) subnetCount(subnet uint32, T int64) uint32 {
	ss := &t.subnets[shardOf(subnet)]
	b := floorDiv(T, SubnetBucket)
	ss.mu.Lock()
	c, ok := ss.m[subnet]
	ss.mu.Unlock()
	switch {
	case !ok:
		return 0
	case b == c.bucket:
		return c.cur + c.prev
	case b == c.bucket+1:
		return c.cur
	case b == c.bucket-1:
		return c.prev // request sedikit telat; bucket sebelum prev sudah tidak diketahui
	}
	return 0
}

/*
Verified melaporkan apakah session req sudah lulus challenge (Challenge dengan
Solved=true yang dijawab OK). Status ini ikut hilang saat session di-evict.
*/
func (t *Tracker) Verified(req *sim.Request) bool {
	sh := &t.shards[shardOf(req.Session)]
	sh.mu.Lock()
	s := sh.live(req.Session, req.T)
	v := s != nil && s.verified
	sh.mu.Unlock()
	return v
}

// Len adalah jumlah session yang sedang disimpan, termasuk yang idle tapi belum tersapu.
func (t *Tracker) Len() int {
	n := 0
	for i := range t.shards {
		sh := &t.shards[i]
		sh.mu.Lock()
		n += len(sh.m)
		sh.mu.Unlock()
	}
	return n
}

// SubnetLen adalah jumlah subnet yang counter-nya sedang disimpan.
func (t *Tracker) SubnetLen() int {
	n := 0
	for i := range t.subnets {
		ss := &t.subnets[i]
		ss.mu.Lock()
		n += len(ss.m)
		ss.mu.Unlock()
	}
	return n
}
