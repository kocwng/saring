/*
Package sim mensimulasikan trafik satu war tiket: ribuan manusia dan beberapa
jenis bot calo yang sama-sama berebut kursi. Semua yang ada di sini bisa diulang
persis dari seed yang sama.

Satuan waktu adalah milidetik, relatif terhadap jam penjualan dibuka (T=0).
Waktu negatif berarti sebelum penjualan dibuka.
*/
package sim

// Route adalah endpoint yang dipanggil sebuah request.
type Route uint8

const (
	Landing   Route = iota // GET /
	Asset                  // GET /static/*: JS, CSS, font
	Event                  // GET /v1/events/{id}, termasuk status buka/belum
	Seats                  // GET /v1/events/{id}/seats, peta kursi
	Beacon                 // POST /v1/telemetry dari JS di halaman
	Hold                   // POST /v1/events/{id}/hold, mengambil kursi
	Checkout               // POST /v1/checkout
	Challenge              // POST /v1/challenge, jawaban challenge
)

var routeNames = [...]string{"landing", "asset", "event", "seats", "beacon", "hold", "checkout", "challenge"}

func (r Route) String() string { return routeNames[r] }

// Main menandai request yang dibuat karena aksi pengguna (atau bot), bukan
// request sampingan yang dikirim browser sendiri seperti asset dan beacon.
func (r Route) Main() bool { return r != Asset && r != Beacon }

// ASN adalah jenis jaringan asal IP, seperti yang bisa dibaca dari database ASN.
type ASN uint8

const (
	Residential ASN = iota
	Mobile
	Datacenter
)

// UA adalah keluarga User-Agent yang dikirim client.
type UA uint8

const (
	Chrome UA = iota
	Safari
	Firefox
	MobileSafari
	ChromeAndroid
	HeadlessChrome
	PythonRequests
	Curl
	GoHTTP
)

var uaNames = [...]string{"chrome", "safari", "firefox", "mobile_safari", "chrome_android", "headless_chrome", "python_requests", "curl", "go_http"}

func (u UA) String() string { return uaNames[u] }

// Script berarti User-Agent library HTTP, bukan browser.
func (u UA) Script() bool { return u == PythonRequests || u == Curl || u == GoHTTP }

// Client adalah hal-hal yang tetap selama satu session dan terlihat di setiap
// request: IP, jaringan asal, User-Agent, dan bentuk header.
type Client struct {
	IP             uint32
	ASN            ASN
	UA             UA
	AcceptLanguage bool // header Accept-Language ada
	BrowserHeaders bool // urutan header sesuai browser asli untuk UA itu
}

// Subnet adalah /24 dari IP client.
func (c *Client) Subnet() uint32 { return c.IP >> 8 }

// Request adalah satu request HTTP yang sampai di server.
type Request struct {
	T       int64  // ms relatif terhadap jam buka
	Session uint32 // id session dari cookie
	Client  *Client
	Route   Route

	// Isi beacon telemetry: jumlah event sejak beacon sebelumnya.
	Mouse, Keys, Touch uint16

	Section int  // bagian kursi yang diminta saat Hold
	Solved  bool // jawaban Challenge benar
}

// Status adalah jawaban server yang memengaruhi langkah berikutnya.
type Status uint8

const (
	OK         Status = iota
	Conflict          // 409: bagian kursi itu sudah habis
	SoldOut           // 410: semua kursi habis
	Challenged        // 403 dengan challenge yang harus dijawab dulu
)

var statusNames = [...]string{"ok", "conflict", "sold_out", "challenged"}

func (s Status) String() string { return statusNames[s] }

/*
Policy adalah titik keputusan di server, dipanggil untuk setiap request
sesuai urutan waktu. Middleware deteksi bot mengimplementasikan interface ini.

Check dipanggil sebelum site memproses request. Kalau mengembalikan true untuk
request Hold, server menjawab Challenged dan kursi tidak diambil. Untuk route
lain nilai kembaliannya diabaikan.

Observe dipanggil sesudahnya dengan status yang dikirim ke client.
*/
type Policy interface {
	Check(req *Request) bool
	Observe(req *Request, st Status)
}

// Allow adalah Policy yang tidak pernah men-challenge siapa pun.
type Allow struct{}

func (Allow) Check(*Request) bool      { return false }
func (Allow) Observe(*Request, Status) {}
