# Saring

Jam 10.00 war tiket dibuka. Jam 10.00 lewat 8 detik, kursinya sudah habis. Sepertiganya jatuh ke calo, yang dua jam kemudian menjualnya lagi dengan harga tiga kali lipat.

Project ini adalah lanjutan kedua dari [War Tiket](https://github.com/kocwng/war-ticket), setelah [Triase](https://github.com/kocwng/triase). Di War Tiket, pertanyaannya adalah bagaimana caranya stok tetap benar saat diserbu. Di sini, pertanyaannya adalah siapa yang menyerbu. Aku ingin tahu seberapa jauh model machine learning kecil bisa membedakan bot calo dari fans yang sama-sama terburu-buru, jika model itu harus memutuskan di tengah request path dalam hitungan mikrodetik.

Saring adalah middleware Go yang memberi skor ke setiap request Hold, yaitu request yang dikirim aplikasi untuk menahan kursi saat ada yang menekan tombol ambil kursi. Jika tingkah session pengirimnya terlalu mirip bot, maka alih-alih mendapat kursi, ia akan mendapatkan challenge. Modelnya adalah gradient boosting yang dilatih di Python, lalu di-export ke Go supaya bisa berjalan tanpa dependency, dengan parity test yang memastikan Go dan Python memberi skor yang sama.

Hasilnya bisa diputar ulang di [kocwng.github.io/saring](https://kocwng.github.io/saring/): denah 1.500 kursi yang terisi di setiap policy, dan enam session yang dilihat dari dekat, lengkap dengan skor model di setiap Hold.

Semua trafiknya berasal dari simulator yang berisi ribuan manusia dan empat jenis bot. Sebagian besar README ini membahas di mana modelnya mulai gagal, karena bagian itulah yang paling menarik.

## Hasilnya

Aku memutar ulang enam war uji (seed 11 sampai 16, yang tidak pernah dipakai untuk training ataupun memilih threshold). Setiap war berisi sekitar 15 ribu manusia, 1.500 order kursi, dan beberapa ratus session bot. Kursinya habis dalam 7 sampai 9 detik.

| Policy | Kursi ke calo | Manusia kena challenge per war | Manusia dapat kursi per war |
|---|---:|---:|---:|
| tanpa proteksi | 31,5% (26–36) | 0 | 1.028 |
| rules lebar | 16,9% (12–19) | 325 | 1.246 |
| rules tegas | 23,9% (18–27) | 0 | 1.141 |
| model | **5,9%** (5–7) | **3** | **1.411** |

Angka di atas adalah median dari enam war, dengan range di dalam kurung.

- **Rules lebar.** Ini rules yang biasa ditulis orang. Challenge diberikan jika User-Agent-nya script atau headless browser, urutan header-nya janggal, IP-nya dari datacenter, ada lebih dari 15 request dalam 5 detik, atau Hold dikirim kurang dari 1 detik setelah halaman pilih kursi terbuka. Kursi calo turun ke 16,9%, tetapi 325 manusia per war ikut kena, kebanyakan pengguna VPN dan fans yang klik-nya cepat.
- **Rules tegas.** Policy ini hanya melihat User-Agent dan urutan header. Tidak ada manusia yang kena, tetapi yang tertangkap juga hanya bot paling polos.
- **Model.** Kursi calo turun ke 5,9%, dan hanya 3 manusia per war yang kena challenge. Hasilnya, sekitar 380 fans lebih banyak mendapat kursi di setiap war.

Keputusan per Hold butuh 9 µs di p50 dan 14 µs di p99 (feature dari state session ditambah 500 tree). Angka itu jauh di bawah budget 1 ms yang aku pasang di awal.

## Seberapa bagus modelnya

Evaluasinya dilakukan per session. Middleware menilai setiap Hold, sehingga sebuah session dihitung kena jika salah satu Hold-nya kena. Threshold dipilih di war validasi (9 dan 10) supaya paling banyak 0,1% session manusia yang kena, lalu dikunci sebelum aku melihat war uji.

| | Recall | Manusia kena | script | headless | farm | mimic |
|---|---:|---:|---:|---:|---:|---:|
| Gradient boosting | 80,6% | 0,08% | 100% | 100% | 84,5% | 39,1% |
| Logistic regression | 32,1% | 0,13% | 100% | 100% | 12,8% | 10,5% |
| Rules lebar | 45,9% | 6,9% | 100% | 96,4% | 27,0% | 43,8% |
| Rules tegas | 17,8% | 0% | 100% | 34,7% | 0% | 0% |

Empat jenis bot-nya:

- **script**: library HTTP dari IP datacenter. Sebagian langsung mengirim Hold tanpa membuka halaman apa pun.
- **headless**: Chromium yang dikendalikan script, dengan jeda antar-klik yang hampir konstan.
- **farm**: browser sungguhan lewat proxy residensial dan seluler, yang dioperasikan puluhan operator dengan setelan masing-masing.
- **mimic**: bot yang dibuat supaya terlihat seperti fans yang sudah siap di depan layar. Jeda antar-klik-nya acak seperti orang (lognormal), dan gerakan mouse-nya palsu.

Mimic memang dibuat supaya sulit ditangkap, dan hasilnya sesuai: hanya 39% yang tertangkap. Jika dilihat per operator, median recall operator mimic adalah 34%, sedangkan operator farm 91%.

Manusia yang kena hampir semuanya persona `fan_ready`: 27 dari 24 ribu session. Mereka adalah orang yang sudah siap di halaman sejak menit-menit terakhir, lalu klik secepat mungkin. Di simulator, mereka adalah kelompok yang paling mirip bot.

Feature yang paling banyak dipakai model (permutation importance di war validasi) adalah berapa lama session berada di halaman pilih kursi sebelum mengirim Hold, rata-rata dan variasi jeda antar-klik, waktu pertama kali session muncul, dan apakah IP-nya berasal dari jaringan seluler.

## Yang tidak bisa ditangkap

Recall 80,6% di atas diukur di war baru, tetapi bot-nya tetap berasal dari keluarga yang sama dengan data training. Bagaimana jika yang muncul adalah jenis bot yang belum pernah dilihat sama sekali?

Untuk menjawabnya, aku melatih ulang model empat kali. Setiap kali, satu keluarga bot aku buang dari training dan validasi, lalu recall keluarga tersebut aku ukur di war uji.

| Keluarga yang disembunyikan | Recall saat belum pernah dilihat | Recall model penuh |
|---|---:|---:|
| script | 100% | 100% |
| headless | 95,1% | 100% |
| farm | **7,7%** | 84,5% |
| mimic | **4,2%** | 39,1% |

Bot script dan headless tetap tertangkap walaupun belum pernah dilihat, karena tingkahnya jauh dari manusia mana pun: script hanya berupa library HTTP dari IP datacenter, dan headless mengklik dengan jeda yang hampir konstan. Bot farm dan mimic, yang memakai browser sungguhan dan meniru ritme manusia, hampir tidak tertangkap. Artinya, model ini hanya mengenali bot yang sudah pernah ia temui, dan hampir buta terhadap bot peniru manusia yang caranya baru. Di dunia nyata, model harus terus dilatih ulang dari kasus yang sudah dikonfirmasi, dan tidak boleh menjadi satu-satunya pertahanan.

## Tiga kali mencoba

Hasil di atas adalah percobaan ketiga. Dua percobaan sebelumnya mengajarkan hal yang menurutku lebih penting daripada angkanya sendiri.

**Percobaan pertama terlalu bagus.** PR-AUC 0,9995, recall 100% di keempat keluarga bot, dan hanya 6 manusia per war yang kena. Saat aku melihat feature mana yang dipakai, ternyata setiap keluarga bot di simulatorku punya satu tanda yang terlalu bersih. Mimic selalu memuat semua asset di setiap halaman karena profil browsernya tanpa cache. Farm selalu memakai delay uniform. Semua manusia mengirim telemetry. Operator sungguhan cukup membalik satu setting untuk menghapus tanda seperti itu. Hasilnya ada di [`results/v1/`](results/v1/).

**Percobaan kedua** memberi setiap operator farm dan mimic setelan sendiri (sebagian memakai cache, sebagian delay lognormal, sebagian memblokir telemetry), menambah manusia yang memakai adblock, dan memberi jitter ke sebagian operator headless. Recall turun ke sekitar 81%, dan angka itu lebih masuk akal.

Setelah itu, aku meminta review independen dengan satu instruksi: cari apa saja yang membuat angkanya salah atau tidak jujur. Ada tiga temuan besar:

1. **Model buta terhadap bot paling murah.** Semua bot di simulator membuka halaman pilih kursi terlebih dahulu sebelum mengirim Hold, sehingga model tidak pernah melihat session yang langsung mengirim Hold. Cookie baru dari python-requests di IP datacenter yang langsung mengirim Hold hanya mendapat skor 0,004, jauh di bawah threshold. Rules lebar justru menangkapnya. Model yang terlihat jauh lebih bagus ternyata kalah dari rules sederhana di kasus paling dasar.
2. **Model dilatih di titik yang berbeda dengan saat dipakai.** Data training hanya berisi Hold pertama setiap session, padahal middleware menilai setiap Hold, termasuk retry setelah kursinya keburu diambil orang lain. Di Hold kedua, manusia kena sepuluh kali lebih sering daripada di Hold pertama (1,5% lawan 0,14%), sehingga angka "0,1% manusia" sebenarnya sekitar 0,3% per orang.
3. **Median-ku salah.** Untuk enam war, aku mengambil median atas, sehingga baseline "tanpa proteksi" terlihat lebih buruk daripada seharusnya.

Di percobaan ketiga, semuanya aku perbaiki. 40% operator script dan 30% operator headless sekarang langsung mengirim Hold tanpa membuka halaman pilih kursi. Data training berisi setiap Hold dengan bobot 1/(jumlah Hold di session tersebut). Threshold dipilih per session dan diletakkan di tengah dua skor, supaya selisih pembulatan antara Go dan Python tidak bisa membalik keputusan. Flag yang mencurigakan (UA script, header janggal, IP datacenter, tanpa Accept-Language) dipasangi monotonic constraint, supaya flag itu tidak bisa menurunkan skor. Cookie baru yang langsung mengirim Hold sekarang mendapat skor 1,0.

## Kena challenge sama saja dengan ditolak

Kursinya habis dalam 7 sampai 9 detik, sedangkan menjawab challenge butuh beberapa detik untuk manusia dan 12 sampai 35 detik untuk layanan solver yang dipakai calo. Hampir semua yang kena challenge pulang tanpa kursi, baik manusia maupun bot. Jadi, "kena challenge" di tabel atas sebenarnya berarti "kehilangan kesempatan", dan itulah alasan threshold-nya aku pasang ketat.

Untuk melihat apakah hasilnya hanya berlaku di war yang sangat cepat, aku mengulang war uji dengan stok dua kali lipat (`make wars-slow`). Tanpa proteksi, calo mendapat 23,5% kursi. Dengan rules lebar 12,8% (369 manusia kena), dan dengan model 4,2% (5 manusia kena). Urutannya tetap sama.

## Cara kerjanya

### Simulator

[`internal/sim`](internal/sim/) adalah simulator berbasis event yang deterministik. Seed yang sama selalu menghasilkan war yang sama persis. Satu war berisi sekitar 1,2 juta request dan selesai dalam sekitar 0,3 detik.

Manusianya punya lima persona: `casual`, `fan_ready` (sudah siap dan klik cepat), `auto_refresh` (memakai extension yang me-refresh halaman dengan interval tetap, sengaja dibuat mirip bot), `mobile_flaky` (sering tap dua kali karena koneksi lambat), dan `keyboard` (tanpa mouse, misalnya pengguna assistive technology). Sebagian memakai VPN atau berada di balik NAT kampus dan CGNAT seluler, sehingga banyak session berbagi satu /24. Sebagian lagi memblokir telemetry dengan adblock.

Server-nya ikut disimulasikan: 1.500 order di 20 bagian kursi, satu Hold berhasil per session, 409 jika bagian itu sudah penuh, dan challenge yang harus dijawab sebelum boleh mengirim Hold lagi. Bot bereaksi terhadap jawaban server. Script yang kena challenge langsung mengganti cookie, sedangkan farm dan mimic menyerahkan challenge ke layanan solver.

### Feature

[`internal/features`](internal/features/) menghitung 26 feature secara online untuk setiap session. Setiap request meng-update state berukuran tetap (sekitar 200 byte per session), tanpa menyimpan riwayat request. Isinya antara lain jumlah halaman, asset per halaman, telemetry per detik, statistik log jeda antar-klik (Welford), jeda dari halaman pilih kursi sampai Hold dikirim, request dalam 5 detik terakhir, jumlah session baru dari /24 yang sama, serta flag dari jaringan dan header.

State-nya disimpan di 64 shard yang masing-masing punya mutex, supaya middleware bisa dipanggil dari banyak goroutine. Observe ditambah Vector butuh sekitar 110 ns tanpa alokasi. Session yang diam lebih dari 10 menit dibuang lewat sweep yang memakai waktu request, bukan jam dinding, sehingga simulasinya tetap deterministik.

Kode ini dipakai di dua tempat. [`cmd/gen`](cmd/gen/) memakainya untuk membuat data training, dan middleware memakainya saat melayani request. Dengan begitu, tidak ada versi Python dari feature yang bisa diam-diam berbeda.

### Training dan export

[`train/train.py`](train/train.py) membagi data per war: 1 sampai 8 untuk training, 9 dan 10 untuk validasi, serta 11 sampai 16 untuk uji. Jumlah tree dipilih dari log-loss validasi. Threshold dipilih dari skor maksimum setiap session manusia di validasi. Dengan hanya 11 dari 11.510 session manusia di atas threshold, interval kepercayaan 95% untuk false positive rate-nya adalah 0,05% sampai 0,17%. Di war uji, angkanya berkisar antara 0,04% dan 0,14% per war.

Model di-export dari struktur tree internal scikit-learn ke JSON. Versi scikit-learn-nya dikunci di 1.9.1 karena struktur itu bukan API publik. Di Go, semua tree diratakan ke satu array node dan dijalankan tanpa alokasi. [`model/parity.csv`](model/parity.csv) berisi 2.400 baris, termasuk ratusan baris dengan nilai kosong di setiap feature yang bisa kosong, dan `go test` akan gagal jika skor Go dan Python berbeda lebih dari 1e-12. Selisih terbesar saat ini adalah 2,2e-16.

### Policy

[`internal/policy`](internal/policy/) berisi rules lebar, rules tegas, model, dan hybrid (rules tegas OR model). Di run terakhir, hybrid dan model memberi hasil yang sama persis, karena model sudah menangkap semua yang ditangkap rules tegas. Untuk production, aku tetap memilih hybrid, karena model ternyata tidak memakai flag UA dan header sama sekali. Bot yang tingkahnya mirip manusia tetapi lupa mengganti User-Agent hanya akan tertangkap oleh rules.

## Dipasang di HTTP

Semua angka di atas berasal dari simulator, yang memanggil policy secara langsung. Untuk memastikan Saring juga berjalan sebagai middleware sungguhan, aku menulis [`internal/httpmw`](internal/httpmw/), site tiket mainan ([`cmd/site`](cmd/site/)), dan load generator ([`cmd/loadgen`](cmd/loadgen/)) yang merekam request stream dari satu war lalu mengirimnya lewat TCP.

Middleware-nya memetakan setiap request HTTP ke request simulator: session dari cookie `sid`, route dari method dan path, serta isi telemetry dan Hold dari body JSON. IP asal, jenis jaringan (ASN), dan verdict urutan header dibaca dari header yang dipasang edge, misalnya CDN atau reverse proxy, dan hanya dipercaya jika request datang dari proxy yang terdaftar. Urutan header harus dinilai di edge karena `net/http` Go mem-parse header ke map, sehingga urutan dan huruf besar-kecilnya sudah hilang sebelum middleware sempat melihatnya.

Hasilnya:

- **Biaya per request.** Tanpa middleware 31 ns, dengan middleware dan model 326 ns, tanpa alokasi. Biaya itu sebagian besar dipakai untuk memetakan request dan meng-update state session. Model hanya dijalankan di Hold, dengan p50 sekitar 4 µs dan p99 di bawah 17 µs.
- **Throughput.** Di loopback dengan 64 koneksi, keempat konfigurasi (tanpa middleware, mapping saja, rules, model) sama-sama berada di kisaran 160 sampai 180 ribu request per detik. Satu round trip HTTP di loopback butuh puluhan mikrodetik, sehingga 0,3 µs dari middleware tenggelam di noise. Angka ini mengukur loopback laptopku, bukan kapasitas production.
- **Keputusan yang sama persis.** Aku memutar ulang 1,38 juta request dari satu war lewat TCP dengan jam sungguhan. Session yang di-challenge sama persis dengan hasil memasukkan request stream yang sama langsung ke policy: 722 dari 722.

Replay HTTP ini tidak reaktif. Bot tidak mengganti cookie setelah kena challenge, dan manusia tidak menjawab challenge, sehingga angkanya tidak bisa dibandingkan langsung dengan tabel war di atas.

## Mencoba sendiri

Butuh Go 1.26 dan [uv](https://docs.astral.sh/uv/).

```bash
make train      # simulasikan war 1..16, latih model, export ke model/model.json
make wars       # putar ulang war uji dengan lima policy
make wars-slow  # sama, dengan stok dua kali lipat
make test       # unit test, termasuk parity Go vs Python
make bench      # benchmark feature tracker dan inference
make http-bench # load test HTTP lewat loopback, sekitar 3,5 menit
make pages      # data untuk halaman replay di docs/
```

`make train` butuh sekitar dua menit di MacBook Air M2.

## Isi repo

```
cmd/gen/            simulasikan war, tulis feature vector di setiap Hold
cmd/war/            putar ulang war uji dengan beberapa policy
internal/sim/       simulator war: persona manusia, empat keluarga bot, server
internal/features/  26 feature online, store ber-shard
internal/model/     inference gradient boosting dari JSON, parity test
internal/policy/    rules lebar, rules tegas, model, hybrid
internal/httpmw/    middleware HTTP: mapping request, header dari edge, challenge
internal/site/      site tiket mainan (stok per bagian, 409/410)
internal/replay/    rekam request stream dari simulator, encoder HTTP, clock replay
cmd/site/           site + middleware sebagai server
cmd/loadgen/        replay war lewat HTTP: throughput, timed, bench
cmd/pages/          tulis docs/data.js untuk halaman replay
train/              training scikit-learn, threshold, leave-one-family-out
model/              model.json dan parity.csv
results/            laporan training dan hasil war (v1 = percobaan pertama)
docs/               halaman replay untuk GitHub Pages
```

## Yang belum sempurna

- **Semua datanya berasal dari simulatorku.** War uji adalah seed baru dari generator yang sama, sehingga recall 80,6% berarti model berhasil mempelajari generator itu. Satu-satunya bukti untuk bot jenis baru adalah tabel leave-one-family-out, dan hasilnya buruk untuk bot yang meniru manusia.
- **Kekuatan model datang dari asumsi delay yang aku tulis sendiri.** Fans yang sudah siap memilih kursi dalam sekitar 3,5 detik, sedangkan bot farm dalam 0,8 sampai 2,5 detik. Recall mimic 39% persis mencerminkan selisih kecil yang aku pasang di situ. Pekerja click farm sungguhan adalah manusia dengan kecepatan manusia, dan model ini tidak akan bisa membedakan mereka.
- **Sampelnya lebih kecil daripada kelihatannya.** Session dari operator yang sama saling berkorelasi. Di war uji ada sekitar 2.800 session farm, tetapi semuanya berasal dari 178 operator, dan session mimic berasal dari 78 operator.
- **Mayoritas manusia di data adalah `fan_ready`**, karena yang datang terlambat tidak sempat mengirim Hold sebelum kursinya habis.
- **Challenge di sini hanya berupa flag `Solved`** di request. Di dunia nyata, challenge bisa berupa CAPTCHA, proof-of-work, atau verifikasi akun, dan masing-masing punya biaya sendiri bagi manusia.
- **Flag UA dan header tidak dipakai model**, karena perilaku script dan headless sudah cukup untuk menangkap mereka. Itulah alasan hybrid lebih aman daripada model saja.
- **Edge harus benar-benar ada.** IP asal, ASN, dan verdict urutan header datang dari header yang dipercaya. Di production, edge-nya harus menghitung semua itu sendiri (database ASN, fingerprint seperti JA4H), dan origin hanya boleh diakses lewat edge. Tanpa header edge, nilainya netral dan hanya feature perilaku yang bekerja.
- **Cookie `sid` belum ditandatangani**, padahal status "sudah lolos challenge" menempel di cookie itu. Bot yang lolos satu challenge bisa membagikan cookie-nya ke worker lain. Di production, `sid` perlu ditandatangani dengan HMAC.
- **State-nya per proses.** Jika dijalankan lebih dari satu replika, dibutuhkan sticky session atau state bersama.
- **Masih ada celah lain.** Di dunia nyata, calo juga memakai akun palsu, kartu kredit berbeda, dan pembelian lewat jalur lain. Middleware di request path hanyalah salah satu lapisan.

## Lisensi

Dual license, [MIT](LICENSE-MIT) atau [Apache 2.0](LICENSE-APACHE), silakan pilih.
