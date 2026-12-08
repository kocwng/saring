package model

import (
	"bufio"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"testing"
)

func names() []string {
	out := make([]string, N)
	for i := range out {
		out[i] = "f" + strconv.Itoa(i)
	}
	return out
}

/*
tinyJSON berisi dua tree yang hasilnya bisa dihitung dengan tangan:

	tree 0: x0 <= 0.5 (NaN ke kiri) ? 1.0
	        : x3 <= 2 (NaN ke kanan) ? -0.5 : 0.25
	tree 1: leaf 0.1
	baseline -1
*/
func tinyJSON(t *testing.T) []byte {
	t.Helper()
	m := map[string]any{
		"version": 1, "kind": "hgb", "features": names(),
		"baseline": -1.0, "threshold": 0.6, "threshold_note": "test",
		"trees": []map[string]any{
			{
				"feature":      []int{0, -1, 3, -1, -1},
				"threshold":    []float64{0.5, 0, 2, 0, 0},
				"left":         []int{1, -1, 3, -1, -1},
				"right":        []int{2, -1, 4, -1, -1},
				"missing_left": []bool{true, false, false, false, false},
				"leaf":         []bool{false, true, false, true, true},
				"value":        []float64{0, 1.0, 0, -0.5, 0.25},
			},
			{
				"feature": []int{-1}, "threshold": []float64{0}, "left": []int{-1}, "right": []int{-1},
				"missing_left": []bool{false}, "leaf": []bool{true}, "value": []float64{0.1},
			},
		},
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTinyModel(t *testing.T) {
	m, err := Parse(tinyJSON(t))
	if err != nil {
		t.Fatal(err)
	}
	nan := math.NaN()
	cases := []struct {
		x0, x3 float64
		raw    float64
	}{
		{0.5, 0, -1 + 1.0 + 0.1},     // tepat di threshold: kiri
		{0.2, 99, -1 + 1.0 + 0.1},    // kiri, x3 tidak dilihat
		{nan, 99, -1 + 1.0 + 0.1},    // NaN di root: missing_left true
		{0.7, 2, -1 - 0.5 + 0.1},     // kanan lalu kiri
		{0.7, 2.01, -1 + 0.25 + 0.1}, // kanan lalu kanan
		{0.7, nan, -1 + 0.25 + 0.1},  // NaN di node 2: missing_left false
	}
	for _, c := range cases {
		var x [N]float64
		x[0], x[3] = c.x0, c.x3
		if got := m.Raw(&x); math.Abs(got-c.raw) > 1e-15 {
			t.Errorf("Raw(x0=%v, x3=%v) = %v, mau %v", c.x0, c.x3, got, c.raw)
		}
		want := 1 / (1 + math.Exp(-c.raw))
		if got := m.Predict(&x); math.Abs(got-want) > 1e-15 {
			t.Errorf("Predict(x0=%v, x3=%v) = %v, mau %v", c.x0, c.x3, got, want)
		}
	}
	if m.Threshold() != 0.6 || m.ThresholdNote() != "test" || m.NumTrees() != 2 || m.NumNodes() != 6 {
		t.Errorf("accessor salah: %v %q %d %d", m.Threshold(), m.ThresholdNote(), m.NumTrees(), m.NumNodes())
	}
	f := m.Features()
	f[0] = "diubah"
	if m.Features()[0] != "f0" {
		t.Error("Features harus mengembalikan salinan")
	}
}

func TestParseRejects(t *testing.T) {
	mutate := func(fn func(m map[string]any)) []byte {
		var m map[string]any
		if err := json.Unmarshal(tinyJSON(t), &m); err != nil {
			t.Fatal(err)
		}
		fn(m)
		b, _ := json.Marshal(m)
		return b
	}
	tree0 := func(m map[string]any) map[string]any { return m["trees"].([]any)[0].(map[string]any) }
	cases := map[string][]byte{
		"bukan json":        []byte("{"),
		"version":           mutate(func(m map[string]any) { m["version"] = 2 }),
		"kind":              mutate(func(m map[string]any) { m["kind"] = "rf" }),
		"feature kurang":    mutate(func(m map[string]any) { m["features"] = names()[:25] }),
		"feature dobel":     mutate(func(m map[string]any) { f := names(); f[1] = "f0"; m["features"] = f }),
		"tanpa baseline":    mutate(func(m map[string]any) { delete(m, "baseline") }),
		"tanpa threshold":   mutate(func(m map[string]any) { delete(m, "threshold") }),
		"tanpa tree":        mutate(func(m map[string]any) { m["trees"] = []any{} }),
		"panjang beda":      mutate(func(m map[string]any) { tree0(m)["value"] = []float64{0, 1} }),
		"feature di luar":   mutate(func(m map[string]any) { tree0(m)["feature"] = []int{26, -1, 3, -1, -1} }),
		"feature negatif":   mutate(func(m map[string]any) { tree0(m)["feature"] = []int{-1, -1, 3, -1, -1} }),
		"leaf punya child":  mutate(func(m map[string]any) { tree0(m)["left"] = []int{1, 2, 3, -1, -1} }),
		"cycle ke root":     mutate(func(m map[string]any) { tree0(m)["right"] = []int{2, -1, 0, -1, -1} }),
		"child di luar":     mutate(func(m map[string]any) { tree0(m)["right"] = []int{2, -1, 5, -1, -1} }),
		"dua parent":        mutate(func(m map[string]any) { tree0(m)["right"] = []int{2, -1, 3, -1, -1} }),
		"tree kosong":       mutate(func(m map[string]any) { m["trees"].([]any)[1] = map[string]any{"leaf": []bool{}} }),
		"root bukan node 0": mutate(func(m map[string]any) { tree0(m)["left"] = []int{2, -1, 3, -1, -1} }),
	}
	for name, b := range cases {
		if _, err := Parse(b); err == nil {
			t.Errorf("%s: Parse harus gagal", name)
		}
	}
}

/*
TestParity membandingkan Go dengan probabilitas Python di parity.csv yang
ditulis train.py. Di-skip kalau model belum dilatih.
*/
func TestParity(t *testing.T) {
	m, xs, want := loadTrained(t)
	worst := 0.0
	for i := range xs {
		got := m.Predict(&xs[i])
		d := math.Abs(got - want[i])
		if !(d <= 1e-12) {
			t.Fatalf("baris %d: go %.17g, python %.17g, selisih %g", i+2, got, want[i], d)
		}
		worst = max(worst, d)
	}
	t.Logf("%d baris cocok, selisih terbesar %g (%d tree, %d node)", len(xs), worst, m.NumTrees(), m.NumNodes())
}

// loadTrained memuat model/model.json dan isi model/parity.csv, atau Skip kalau belum ada.
func loadTrained(tb testing.TB) (*Model, [][N]float64, []float64) {
	tb.Helper()
	m, err := Load("../../model/model.json")
	if errors.Is(err, fs.ErrNotExist) {
		tb.Skip("model/model.json belum ada, jalankan train/train.py dulu")
	}
	if err != nil {
		tb.Fatal(err)
	}
	f, err := os.Open("../../model/parity.csv")
	if errors.Is(err, fs.ErrNotExist) {
		tb.Skip("model/parity.csv belum ada")
	}
	if err != nil {
		tb.Fatal(err)
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<16), 1<<20)
	if !sc.Scan() {
		tb.Fatal("parity.csv kosong")
	}
	header := sc.Text()
	if want := strings.Join(append(m.Features(), "proba"), ","); header != want {
		tb.Fatalf("header parity.csv tidak cocok dengan feature model:\n%s\n%s", header, want)
	}
	var xs [][N]float64
	var probs []float64
	for sc.Scan() {
		parts := strings.Split(sc.Text(), ",")
		if len(parts) != N+1 {
			tb.Fatalf("baris %d: %d kolom", len(xs)+2, len(parts))
		}
		var x [N]float64
		for i := 0; i < N; i++ {
			x[i] = parseField(tb, parts[i])
		}
		xs = append(xs, x)
		probs = append(probs, parseField(tb, parts[N]))
	}
	if err := sc.Err(); err != nil {
		tb.Fatal(err)
	}
	if len(xs) == 0 {
		tb.Fatal("parity.csv tanpa baris data")
	}
	return m, xs, probs
}

func parseField(tb testing.TB, s string) float64 {
	tb.Helper()
	if s == "" {
		return math.NaN()
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		tb.Fatal(err)
	}
	return v
}

/*
randomJSON membuat model acak yang ukurannya mirip model asli (pohon seimbang
dengan 16 leaf, 100 tree) untuk benchmark yang tidak bergantung pada file.
*/
func randomJSON(tb testing.TB, trees, depth int) []byte {
	tb.Helper()
	r := rand.New(rand.NewPCG(1, 2))
	ts := make([]treeJSON, trees)
	for k := range ts {
		t := &ts[k]
		var grow func(d int) int
		grow = func(d int) int {
			i := len(t.Leaf)
			t.Feature = append(t.Feature, -1)
			t.Threshold = append(t.Threshold, 0)
			t.Left = append(t.Left, -1)
			t.Right = append(t.Right, -1)
			t.MissingLeft = append(t.MissingLeft, false)
			t.Leaf = append(t.Leaf, true)
			t.Value = append(t.Value, 0)
			if d == depth {
				t.Value[i] = r.NormFloat64() * 0.1
				return i
			}
			t.Leaf[i] = false
			t.Feature[i] = r.IntN(N)
			t.Threshold[i] = r.NormFloat64()
			t.MissingLeft[i] = r.IntN(2) == 0
			l := grow(d + 1)
			rr := grow(d + 1)
			t.Left[i], t.Right[i] = l, rr
			return i
		}
		grow(0)
	}
	base, thr := -2.0, 0.5
	b, err := json.Marshal(fileFormat{Version: 1, Kind: "hgb", Features: names(), Baseline: &base, Threshold: &thr, Trees: ts})
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

func randomVectors(n int) [][N]float64 {
	r := rand.New(rand.NewPCG(3, 4))
	xs := make([][N]float64, n)
	for i := range xs {
		for j := range xs[i] {
			if r.IntN(20) == 0 {
				xs[i][j] = math.NaN()
			} else {
				xs[i][j] = r.NormFloat64()
			}
		}
	}
	return xs
}

func TestPredictNoAlloc(t *testing.T) {
	m, err := Parse(randomJSON(t, 100, 4))
	if err != nil {
		t.Fatal(err)
	}
	xs := randomVectors(64)
	i := 0
	allocs := testing.AllocsPerRun(1000, func() {
		_ = m.Predict(&xs[i%len(xs)])
		i++
	})
	if allocs != 0 {
		t.Errorf("Predict alokasi %v kali per panggilan, harus 0", allocs)
	}
}

var sink float64

func BenchmarkPredict(b *testing.B) {
	m, err := Parse(randomJSON(b, 100, 4))
	if err != nil {
		b.Fatal(err)
	}
	benchModel(b, m, randomVectors(1024))
}

// BenchmarkPredictTrained memakai model hasil train.py dengan baris parity.csv sebagai input.
func BenchmarkPredictTrained(b *testing.B) {
	m, xs, _ := loadTrained(b)
	b.ReportMetric(float64(m.NumTrees()), "trees")
	benchModel(b, m, xs)
}

func benchModel(b *testing.B, m *Model, xs [][N]float64) {
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		sink += m.Predict(&xs[i%len(xs)])
		i++
	}
}
