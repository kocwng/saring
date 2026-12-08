/*
gen menjalankan beberapa war tanpa proteksi dan menulis satu baris untuk setiap
Hold: feature vector yang dilihat middleware saat itu, plus label dan keluarga
yang hanya dipakai untuk training dan evaluasi. hold_idx adalah urutan Hold di
session itu (0 untuk yang pertama). Middleware menilai setiap Hold, jadi data
training juga harus berisi Hold kedua dan seterusnya, bukan cuma yang pertama.

	go run ./cmd/gen -wars 1-16 -out data/gen/sessions.csv
*/
package main

import (
	"bufio"
	"flag"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"saring/internal/features"
	"saring/internal/policy"
	"saring/internal/sim"
	"saring/internal/warset"
)

func main() {
	wars := flag.String("wars", "1-16", "war seeds, contoh 1-16 atau 1,3,5-7")
	out := flag.String("out", "data/gen/sessions.csv", "file CSV keluaran")
	flag.Parse()

	seeds, err := warset.Parse(*wars)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		log.Fatal(err)
	}
	f, err := os.Create(*out)
	if err != nil {
		log.Fatal(err)
	}
	w := bufio.NewWriterSize(f, 1<<20)

	w.WriteString("war,session,label,family,persona,hold_idx")
	for _, n := range features.Names {
		w.WriteString(",")
		w.WriteString(n)
	}
	w.WriteString("\n")

	var buf []byte
	for _, seed := range seeds {
		start := time.Now()
		war := sim.New(sim.DefaultConfig(seed))
		rows := 0
		snap := policy.NewSnapshot(func(req *sim.Request, x *[features.N]float64) {
			info := war.Info(req.Session)
			buf = buf[:0]
			buf = strconv.AppendInt(buf, seed, 10)
			buf = append(buf, ',')
			buf = strconv.AppendUint(buf, uint64(req.Session), 10)
			buf = append(buf, ',')
			buf = strconv.AppendInt(buf, int64(info.Label), 10)
			buf = append(buf, ',')
			buf = append(buf, info.Family...)
			buf = append(buf, ',')
			buf = append(buf, info.Persona...)
			buf = append(buf, ',')
			buf = strconv.AppendInt(buf, int64(x[features.Holds]), 10)
			for _, v := range x {
				buf = append(buf, ',')
				if !math.IsNaN(v) {
					buf = strconv.AppendFloat(buf, v, 'g', -1, 64)
				}
			}
			buf = append(buf, '\n')
			w.Write(buf) // error bufio.Writer bersifat sticky, dicek di Flush
			rows++
		})
		snap.Every = true
		o := war.Run(snap)
		log.Printf("war %d: %d rows, %d requests, %.1fs", seed, rows, o.Requests, time.Since(start).Seconds())
	}
	if err := w.Flush(); err != nil {
		log.Fatal(err)
	}
	if err := f.Close(); err != nil {
		log.Fatal(err)
	}
}
