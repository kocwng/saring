.PHONY: test test-race data train wars wars-slow bench site loadgen http-bench pages all

WARS_TRAIN ?= 1-16
WARS_TEST  ?= 11-16
POLICY     ?= model

test:              ## Unit tests, termasuk parity Go vs Python di model/parity.csv
	go vet ./...
	go test ./...

data:              ## Simulasikan war 1..16 dan tulis feature vector di setiap Hold
	go run ./cmd/gen -wars $(WARS_TRAIN) -out data/gen/sessions.csv

train: data        ## Latih HGB + baseline, pilih threshold di war validasi, ekspor model/model.json
	cd train && uv run python train.py --data ../data/gen/sessions.csv --out ..

wars:              ## Putar ulang war uji dengan lima policy (none, rules, model, hybrid)
	go run ./cmd/war -wars $(WARS_TEST) -model model/model.json -out results/wars.json

wars-slow:         ## Sama, tapi stok 2x supaya war tidak habis dalam 8 detik
	go run ./cmd/war -wars $(WARS_TEST) -model model/model.json -stock 3000 -out results/wars-stock3000.json

bench:             ## Benchmark feature tracker dan inference
	go test -run xxx -bench . -benchmem ./internal/features ./internal/model ./internal/policy

test-race:         ## Test middleware, site, dan replay dengan -race
	go test -race ./internal/httpmw ./internal/site ./internal/replay

site:              ## Situs tiket mainan di belakang middleware, POLICY=off|none|rules|model, buka 30 s sesudah start
	go run ./cmd/site -policy $(POLICY) -model model/model.json -addr 127.0.0.1:8080 -open 30s

loadgen:           ## Build bin/site dan bin/loadgen
	go build -o bin/site ./cmd/site
	go build -o bin/loadgen ./cmd/loadgen

http-bench: loadgen ## Biaya middleware (go test -bench), throughput HTTP per policy, dan cek end-to-end; sekitar 4 menit
	go test -run xxx -bench BenchmarkMiddleware -benchmem -count 5 ./internal/httpmw | tee results/httpmw-bench.txt
	bin/loadgen -mode bench -site bin/site -model model/model.json -gobench results/httpmw-bench.txt -out results/http-bench.json

pages:             ## Tulis docs/data.js untuk halaman replay di GitHub Pages
	go run ./cmd/pages -model model/model.json -out docs/data.js

all: train wars wars-slow test
