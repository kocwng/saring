package sim

import (
	"math"
	"math/rand/v2"
)

// Tag stream per keluarga actor (32 bit atas), nomor urut di 32 bit bawah.
const (
	tagHuman    uint64 = 1 << 32
	tagScript   uint64 = 2 << 32
	tagHeadless uint64 = 3 << 32
	tagFarm     uint64 = 4 << 32
	tagMimic    uint64 = 5 << 32
)

var botFamilies = []string{"script", "headless", "farm", "mimic"}

/*
build menyusun ulang site dan populasi dari seed. Manusia dan bot punya
generator populasi sendiri, jadi mengubah HumanScale tidak menggeser jumlah
atau sifat bot, dan sebaliknya.
*/
func (w *War) build() {
	cfg := w.cfg
	seed := cfg.Seed

	w.left = make([]int, cfg.Sections)
	for i := range w.left {
		w.left[i] = cfg.Stock / cfg.Sections
		if i < cfg.Stock%cfg.Sections {
			w.left[i]++
		}
	}
	w.remaining, w.soldOut, w.soldOutAt = cfg.Stock, false, 0
	w.q, w.seq, w.count, w.routes = w.q[:0], 0, 0, [8]int64{}
	w.sess, w.agents, w.ops = w.sess[:0], nil, 0

	rp := newRand(seed, streamPools)
	w.vpn = subnets(rp, 30)
	w.campus = subnets(rp, 10)
	w.cgnat = subnets(rp, 50)

	// Manusia: porsi persona di-jitter ±20% per war lalu dinormalkan.
	rh := newRand(seed, streamHumans)
	shares := make([]float64, len(humanPersonas))
	for i, p := range humanPersonas {
		shares[i] = p.share * unif(0.8, 1.2).draw(rh)
	}
	humans := int(math.Round(unif(12_000, 18_000).draw(rh) * cfg.HumanScale))
	for i := range humans {
		p := humanPersonas[choose(rh, shares)]
		w.addFlow(p, tagHuman|uint64(i), w.nextOp())
	}

	// Bot: tiap keluarga punya faktor skala sendiri f ~ uni(0.6, 1.4).
	rb := newRand(seed, streamBots)
	var f [4]float64
	for i := range f {
		f[i] = unif(0.6, 1.4).draw(rb) * cfg.BotScale
	}
	scale := func(n float64, i int) int { return int(math.Round(n * f[i])) }

	stream := tagScript
	cold := quota(rb, scale(15, 0), 0.4)
	for i := range cold {
		stream += uint64(w.addScriptOperator(rb, w.nextOp(), stream, cold[i]))
	}
	skip := quota(rb, scale(20, 1), 0.3)
	for i := range skip {
		w.addHeadlessOperator(rb, w.nextOp(), tagHeadless|uint64(i), skip[i])
	}
	w.addFlowOperators(rb, "farm", tagFarm, scale(unif(400, 600).draw(rb), 2), between(rb, 20, 40), farmOperator)
	w.addFlowOperators(rb, "mimic", tagMimic, scale(unif(100, 200).draw(rb), 3), between(rb, 10, 20), mimicOperator)
}

/*
addFlowOperators membagi session farm atau mimic ke beberapa operator. Setiap
operator menarik setelannya sekali, lalu setiap session memilih operator
secara acak, jadi ukuran operator tidak rata seperti di dunia nyata.
*/
func (w *War) addFlowOperators(rb *rand.Rand, family string, tag uint64, sessions, operators int, config func(*rand.Rand) *persona) {
	operators = min(operators, sessions)
	ps := make([]*persona, operators)
	ids := make([]int, operators)
	for i := range ps {
		ps[i], ids[i] = config(rb), w.nextOp()
	}
	for i := range sessions {
		k := rb.IntN(operators)
		w.addFlow(ps[k], tag|uint64(i), ids[k])
	}
}

/*
quota menandai tepat round(share*n) dari n operator secara acak. Dipakai untuk
setelan yang harus selalu muncul di setiap war (operator cold, headless tanpa
Seats), supaya data latih tidak bergantung pada keberuntungan seed.
*/
func quota(r *rand.Rand, n int, share float64) []bool {
	marks := make([]bool, n)
	k := int(math.Round(share * float64(n)))
	for _, i := range r.Perm(n)[:k] {
		marks[i] = true
	}
	return marks
}

// nextOp memberi nomor operator yang unik di seluruh war.
func (w *War) nextOp() int {
	w.ops++
	return w.ops
}

func subnets(r *rand.Rand, n int) []uint32 {
	s := make([]uint32, n)
	for i := range s {
		s[i] = r.Uint32() >> 8
	}
	return s
}

// PersonaStats adalah hasil per persona manusia, dihitung per orang.
type PersonaStats struct {
	Persons         int `json:"persons"`
	Attempted       int `json:"attempted"` // pernah mengirim Hold
	GotSeat         int `json:"got_seat"`
	Challenged      int `json:"challenged"` // pernah di-challenge
	GaveUp          int `json:"gave_up"`    // gagal menjawab challenge lalu pergi
	Holds           int `json:"holds"`
	HoldsChallenged int `json:"holds_challenged"`
}

// FamilyStats adalah hasil per keluarga bot.
type FamilyStats struct {
	Operators          int `json:"operators"`
	Sessions           int `json:"sessions"` // termasuk hasil rotasi
	SessionsChallenged int `json:"sessions_challenged"`
	Holds              int `json:"holds"`
	HoldsChallenged    int `json:"holds_challenged"`
	Seats              int `json:"seats"`
}

/*
Outcome adalah ringkasan satu war. Hitungan manusia memakai orang, bukan
session (manusia tidak merotasi cookie, jadi keduanya sama kecuali dicatat lain).
*/
type Outcome struct {
	Seed      int64            `json:"seed"`
	Stock     int              `json:"stock"`
	Requests  int64            `json:"requests"`
	Routes    map[string]int64 `json:"routes"`
	SoldOut   bool             `json:"sold_out"`
	SoldOutMs int64            `json:"sold_out_ms"` // T saat kursi terakhir terjual, -1 kalau tidak habis

	SeatsHuman  int `json:"seats_human"`
	SeatsBot    int `json:"seats_bot"`
	SeatsUnsold int `json:"seats_unsold"`

	Humans                  int `json:"humans"`
	HumansAttempted         int `json:"humans_attempted"` // pernah mengirim Hold
	HumansGotSeat           int `json:"humans_got_seat"`
	HumanSessionsChallenged int `json:"human_sessions_challenged"`
	HumansGaveUpChallenge   int `json:"humans_gave_up_challenge"`  // gagal menjawab lalu pergi
	HumansChallengedNoSeat  int `json:"humans_challenged_no_seat"` // pernah di-challenge dan pulang tanpa kursi
	HoldsHuman              int `json:"holds_human"`
	HoldsHumanChallenged    int `json:"holds_human_challenged"`

	BotOperators          int `json:"bot_operators"`
	BotSessions           int `json:"bot_sessions"`
	BotSessionsChallenged int `json:"bot_sessions_challenged"`
	HoldsBot              int `json:"holds_bot"`
	HoldsBotChallenged    int `json:"holds_bot_challenged"`
	HoldsChallenged       int `json:"holds_challenged"`

	Personas map[string]PersonaStats `json:"personas"`
	Families map[string]FamilyStats  `json:"families"`
}

func (w *War) outcome() Outcome {
	o := Outcome{
		Seed:     w.cfg.Seed,
		Stock:    w.cfg.Stock,
		Requests: w.count,
		Routes:   map[string]int64{},
		SoldOut:  w.soldOut, SoldOutMs: -1,
		SeatsUnsold: w.remaining,
		Personas:    map[string]PersonaStats{},
		Families:    map[string]FamilyStats{},
	}
	if w.soldOut {
		o.SoldOutMs = w.soldOutAt
	}
	for r, n := range w.routes {
		o.Routes[Route(r).String()] = n
	}
	for _, p := range humanPersonas {
		o.Personas[p.name] = PersonaStats{}
	}
	ops := map[int]bool{}
	for _, f := range botFamilies {
		o.Families[f] = FamilyStats{}
	}

	for _, a := range w.agents {
		if a.label == 0 {
			ps := o.Personas[a.persona]
			ps.Persons++
			ps.Holds += a.holds
			ps.HoldsChallenged += a.holdsChallenged
			o.Humans++
			o.SeatsHuman += a.seats
			o.HoldsHuman += a.holds
			o.HoldsHumanChallenged += a.holdsChallenged
			if a.attempted {
				ps.Attempted++
				o.HumansAttempted++
			}
			if a.seats > 0 {
				ps.GotSeat++
				o.HumansGotSeat++
			}
			if a.challenged {
				ps.Challenged++
				if a.seats == 0 {
					o.HumansChallengedNoSeat++
				}
			}
			if a.gaveUp {
				ps.GaveUp++
				o.HumansGaveUpChallenge++
			}
			o.Personas[a.persona] = ps
			continue
		}
		fs := o.Families[a.family]
		if !ops[a.operator] {
			ops[a.operator] = true
			fs.Operators++
			o.BotOperators++
		}
		fs.Sessions += a.sessions
		fs.Holds += a.holds
		fs.HoldsChallenged += a.holdsChallenged
		fs.Seats += a.seats
		o.Families[a.family] = fs
		o.SeatsBot += a.seats
		o.BotSessions += a.sessions
		o.HoldsBot += a.holds
		o.HoldsBotChallenged += a.holdsChallenged
	}
	for i := range w.sess {
		s := &w.sess[i]
		if !s.challenged {
			continue
		}
		if s.a.label == 0 {
			o.HumanSessionsChallenged++
			continue
		}
		o.BotSessionsChallenged++
		fs := o.Families[s.a.family]
		fs.SessionsChallenged++
		o.Families[s.a.family] = fs
	}
	o.HoldsChallenged = o.HoldsHumanChallenged + o.HoldsBotChallenged
	return o
}
