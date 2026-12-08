package sim

import (
	"math"
	"math/rand/v2"
)

/*
Semua angka acak di simulator berasal dari *rand.Rand PCG yang diturunkan dari
seed war ditambah nomor stream. Setiap actor punya stream sendiri, jadi kalau
policy mengubah jalan cerita satu actor, tarikan angka acak actor lain tidak
ikut bergeser.
*/

// Nomor stream untuk generator tingkat populasi. Actor memakai tag keluarga di
// 32 bit atas dan nomor urut di bawahnya, jadi tidak bisa bertabrakan.
const (
	streamPools  uint64 = 0xFFFF_0001 << 32
	streamHumans uint64 = 0xFFFF_0002 << 32
	streamBots   uint64 = 0xFFFF_0003 << 32
)

// mix adalah finalizer splitmix64: seed yang berdekatan jadi stream yang jauh berbeda.
func mix(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

func newRand(seed int64, stream uint64) *rand.Rand {
	return rand.New(rand.NewPCG(mix(uint64(seed)), mix(stream)))
}

/*
dist adalah distribusi jeda dalam milidetik: lognormal (median, sigma) atau
uniform [a, b]. Disimpan sebagai nilai supaya parameter persona bisa ditulis
sebagai tabel yang mudah dibaca.
*/
type dist struct {
	log  bool
	a, b float64
}

func logn(median, sigma float64) dist { return dist{log: true, a: median, b: sigma} }
func unif(a, b float64) dist          { return dist{a: a, b: b} }

func (d dist) draw(r *rand.Rand) float64 {
	if d.log {
		return d.a * math.Exp(d.b*r.NormFloat64())
	}
	return d.a + (d.b-d.a)*r.Float64()
}

// ms membulatkan ke milidetik, minimal 1 supaya waktu selalu maju.
func (d dist) ms(r *rand.Rand) int64 {
	v := int64(math.Round(d.draw(r)))
	if v < 1 {
		v = 1
	}
	return v
}

// between mengambil bilangan bulat uniform di [lo, hi].
func between(r *rand.Rand, lo, hi int) int { return lo + r.IntN(hi-lo+1) }

// poisson memakai cara Knuth untuk lambda kecil dan pendekatan normal untuk lambda besar.
func poisson(r *rand.Rand, lambda float64) int {
	if lambda <= 0 {
		return 0
	}
	if lambda < 30 {
		limit := math.Exp(-lambda)
		p := r.Float64()
		k := 0
		for p > limit {
			p *= r.Float64()
			k++
		}
		return k
	}
	v := math.Round(lambda + math.Sqrt(lambda)*r.NormFloat64())
	if v < 0 {
		return 0
	}
	return int(v)
}

func clamp16(n int) uint16 {
	if n > math.MaxUint16 {
		return math.MaxUint16
	}
	return uint16(n)
}

// choose mengambil indeks sesuai bobot (bobot tidak harus berjumlah 1).
func choose(r *rand.Rand, weights []float64) int {
	sum := 0.0
	for _, w := range weights {
		sum += w
	}
	x := r.Float64() * sum
	for i, w := range weights {
		if x < w {
			return i
		}
		x -= w
	}
	return len(weights) - 1
}

// zipfExp adalah eksponen popularitas bagian kursi: bagian depan paling dicari.
const zipfExp = 1.1

func zipfWeights(n int) []float64 {
	w := make([]float64, n)
	for k := range w {
		w[k] = 1 / math.Pow(float64(k+1), zipfExp)
	}
	return w
}
