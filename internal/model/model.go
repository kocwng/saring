/*
Package model memuat model gradient boosting hasil train/train.py dan menghitung
probabilitas bot untuk satu feature vector. Format JSON-nya sederhana: baseline,
threshold, dan daftar tree dalam bentuk array paralel per node, persis seperti
`_predictors[i][0].nodes` milik HistGradientBoostingClassifier di scikit-learn.

Setelah di-parse, semua node dari semua tree diratakan ke satu slice yang
berurutan supaya Predict cukup melompat-lompat di memori yang sama, tanpa
alokasi. Model tidak berubah setelah dimuat, jadi aman dipakai dari banyak
goroutine sekaligus.
*/
package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
)

/*
N adalah jumlah feature yang diharapkan. Sengaja ditulis ulang di sini (bukan
import dari internal/features) supaya package ini berdiri sendiri; Parse menolak
model yang jumlah feature-nya lain.
*/
const N = 26

// fileFormat adalah bentuk JSON yang ditulis train.py.
type fileFormat struct {
	Version       int        `json:"version"`
	Kind          string     `json:"kind"`
	Features      []string   `json:"features"`
	Baseline      *float64   `json:"baseline"`
	Threshold     *float64   `json:"threshold"`
	ThresholdNote string     `json:"threshold_note"`
	Trees         []treeJSON `json:"trees"`
}

type treeJSON struct {
	Feature     []int     `json:"feature"`
	Threshold   []float64 `json:"threshold"`
	Left        []int     `json:"left"`
	Right       []int     `json:"right"`
	MissingLeft []bool    `json:"missing_left"`
	Leaf        []bool    `json:"leaf"`
	Value       []float64 `json:"value"`
}

/*
node adalah satu node yang sudah diratakan. Untuk leaf, feat bernilai -1 dan
thr menyimpan nilai leaf, jadi satu node muat dalam 24 byte. left dan right
adalah index absolut di Model.nodes.
*/
type node struct {
	thr      float64
	left     int32
	right    int32
	feat     int16
	missLeft bool
}

// Model adalah model yang siap dipakai. Nilai nol tidak valid, pakai Load atau Parse.
type Model struct {
	nodes     []node
	roots     []int32
	baseline  float64
	threshold float64
	note      string
	features  []string
}

// Load membaca dan memvalidasi model JSON dari file.
func Load(path string) (*Model, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	m, err := Parse(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return m, nil
}

// Parse memvalidasi model JSON lalu meratakan semua tree.
func Parse(b []byte) (*Model, error) {
	var f fileFormat
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("model: json: %w", err)
	}
	if f.Version != 1 {
		return nil, fmt.Errorf("model: version %d tidak dikenal", f.Version)
	}
	if f.Kind != "hgb" {
		return nil, fmt.Errorf("model: kind %q tidak dikenal", f.Kind)
	}
	if len(f.Features) != N {
		return nil, fmt.Errorf("model: butuh %d feature, ada %d", N, len(f.Features))
	}
	seen := make(map[string]bool, N)
	for _, name := range f.Features {
		if name == "" || seen[name] {
			return nil, fmt.Errorf("model: nama feature kosong atau dobel: %q", name)
		}
		seen[name] = true
	}
	if f.Baseline == nil || !finite(*f.Baseline) {
		return nil, errors.New("model: baseline hilang atau tidak finite")
	}
	if f.Threshold == nil || math.IsNaN(*f.Threshold) {
		return nil, errors.New("model: threshold hilang")
	}
	if len(f.Trees) == 0 {
		return nil, errors.New("model: tidak ada tree")
	}

	m := &Model{
		roots:     make([]int32, 0, len(f.Trees)),
		baseline:  *f.Baseline,
		threshold: *f.Threshold,
		note:      f.ThresholdNote,
		features:  append([]string(nil), f.Features...),
	}
	total := 0
	for _, t := range f.Trees {
		total += len(t.Leaf)
	}
	if total > math.MaxInt32 {
		return nil, errors.New("model: terlalu banyak node")
	}
	m.nodes = make([]node, 0, total)
	for ti := range f.Trees {
		if err := m.addTree(&f.Trees[ti]); err != nil {
			return nil, fmt.Errorf("model: tree %d: %w", ti, err)
		}
	}
	return m, nil
}

/*
addTree memvalidasi satu tree lalu menambahkannya ke m.nodes. Syaratnya: node 0
adalah root, child selalu punya index lebih besar dari parent (jadi tidak ada
cycle dan walk pasti berhenti), dan setiap node selain root punya tepat satu
parent (jadi semua node terjangkau dari root).
*/
func (m *Model) addTree(t *treeJSON) error {
	n := len(t.Leaf)
	if n == 0 {
		return errors.New("tidak punya node")
	}
	if len(t.Feature) != n || len(t.Threshold) != n || len(t.Left) != n ||
		len(t.Right) != n || len(t.MissingLeft) != n || len(t.Value) != n {
		return errors.New("panjang array per node tidak sama")
	}
	parents := make([]int, n)
	for i := 0; i < n; i++ {
		if t.Leaf[i] {
			if t.Left[i] != -1 || t.Right[i] != -1 {
				return fmt.Errorf("leaf %d punya child", i)
			}
			if !finite(t.Value[i]) {
				return fmt.Errorf("leaf %d: value tidak finite", i)
			}
			continue
		}
		if t.Feature[i] < 0 || t.Feature[i] >= N {
			return fmt.Errorf("node %d: feature %d di luar range", i, t.Feature[i])
		}
		if math.IsNaN(t.Threshold[i]) {
			return fmt.Errorf("node %d: threshold NaN", i)
		}
		for _, c := range [2]int{t.Left[i], t.Right[i]} {
			if c <= i || c >= n {
				return fmt.Errorf("node %d: child %d tidak valid", i, c)
			}
			parents[c]++
		}
	}
	for i := 1; i < n; i++ {
		if parents[i] != 1 {
			return fmt.Errorf("node %d punya %d parent", i, parents[i])
		}
	}

	base := int32(len(m.nodes))
	m.roots = append(m.roots, base)
	for i := 0; i < n; i++ {
		if t.Leaf[i] {
			m.nodes = append(m.nodes, node{thr: t.Value[i], feat: -1})
			continue
		}
		m.nodes = append(m.nodes, node{
			thr:      t.Threshold[i],
			left:     base + int32(t.Left[i]),
			right:    base + int32(t.Right[i]),
			feat:     int16(t.Feature[i]),
			missLeft: t.MissingLeft[i],
		})
	}
	return nil
}

/*
Raw mengembalikan skor mentah (log-odds): baseline ditambah nilai leaf tiap
tree, dijumlah berurutan dari tree pertama seperti sklearn supaya hasilnya sama
sampai bit terakhir. Di setiap split, jalan ke kiri kalau x[f] <= threshold;
kalau x[f] NaN, ke kiri hanya bila missing_left.
*/
func (m *Model) Raw(x *[N]float64) float64 {
	raw := m.baseline
	nodes := m.nodes
	for _, i := range m.roots {
		for {
			nd := &nodes[i]
			if nd.feat < 0 {
				raw += nd.thr
				break
			}
			v := x[nd.feat]
			if v <= nd.thr || (v != v && nd.missLeft) {
				i = nd.left
			} else {
				i = nd.right
			}
		}
	}
	return raw
}

// Predict mengembalikan probabilitas bot, sigmoid dari Raw.
func (m *Model) Predict(x *[N]float64) float64 {
	return 1 / (1 + math.Exp(-m.Raw(x)))
}

// Threshold adalah batas probabilitas yang dipilih di validation: challenge kalau Predict >= Threshold.
func (m *Model) Threshold() float64 { return m.threshold }

// ThresholdNote menjelaskan cara threshold dipilih, disalin dari JSON.
func (m *Model) ThresholdNote() string { return m.note }

// Features mengembalikan nama feature sesuai urutan vector. Slice-nya salinan.
func (m *Model) Features() []string { return append([]string(nil), m.features...) }

// NumTrees adalah jumlah tree di model.
func (m *Model) NumTrees() int { return len(m.roots) }

// NumNodes adalah jumlah node dari semua tree.
func (m *Model) NumNodes() int { return len(m.nodes) }

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
