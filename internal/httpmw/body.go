package httpmw

import (
	"bytes"

	"saring/internal/sim"
)

/*
parseBody mengisi field body ke req sesuai route-nya:

	Beacon     {"mouse":n,"keys":n,"touch":n}
	Hold       {"section":n}
	Challenge  {"solved":bool}

encoding/json memakai reflection dan mengalokasi, jadi di sini ada scanner
kecil untuk objek JSON datar. Nama key dicocokkan tanpa membedakan huruf
besar kecil, sama seperti encoding/json, supaya middleware dan handler di
belakangnya tidak membaca body yang sama secara berbeda. Key yang tidak
dikenal dilewati. Body yang tidak valid (nested, angka pecahan, sintaks
rusak) membuat semua field kembali ke nilai awal: hitungan beacon nol, Hold
tanpa bagian kursi (Section -1, sama dengan bagian yang tidak ada), dan
Challenge tidak terjawab.
*/
func parseBody(b []byte, req *sim.Request) {
	if req.Route == sim.Hold {
		req.Section = -1
	}
	if !scanObject(b, req) {
		req.Mouse, req.Keys, req.Touch, req.Solved = 0, 0, 0, false
		if req.Route == sim.Hold {
			req.Section = -1
		}
	}
}

var (
	keyMouse   = []byte("mouse")
	keyKeys    = []byte("keys")
	keyTouch   = []byte("touch")
	keySection = []byte("section")
	keySolved  = []byte("solved")
)

func scanObject(b []byte, req *sim.Request) bool {
	i := skipWS(b, 0)
	if i >= len(b) || b[i] != '{' {
		return false
	}
	i = skipWS(b, i+1)
	if i < len(b) && b[i] == '}' {
		return skipWS(b, i+1) == len(b)
	}
	for {
		key, j, ok := scanString(b, i)
		if !ok {
			return false
		}
		i = skipWS(b, j)
		if i >= len(b) || b[i] != ':' {
			return false
		}
		i = skipWS(b, i+1)
		if i >= len(b) {
			return false
		}

		var (
			num            int64
			isNum, isBool  bool
			boolVal, valid bool
		)
		switch c := b[i]; {
		case c == '"':
			_, i, valid = scanString(b, i)
		case c == 't' && bytes.HasPrefix(b[i:], []byte("true")):
			i, isBool, boolVal, valid = i+4, true, true, true
		case c == 'f' && bytes.HasPrefix(b[i:], []byte("false")):
			i, isBool, valid = i+5, true, true
		case c == 'n' && bytes.HasPrefix(b[i:], []byte("null")):
			i, valid = i+4, true
		case c == '-' || (c >= '0' && c <= '9'):
			num, i, valid = scanInt(b, i)
			isNum = true
		}
		if !valid {
			return false
		}

		switch req.Route {
		case sim.Beacon:
			if isNum {
				switch {
				case bytes.EqualFold(key, keyMouse):
					req.Mouse = clampU16(num)
				case bytes.EqualFold(key, keyKeys):
					req.Keys = clampU16(num)
				case bytes.EqualFold(key, keyTouch):
					req.Touch = clampU16(num)
				}
			}
		case sim.Hold:
			if isNum && bytes.EqualFold(key, keySection) {
				req.Section = int(max(min(num, 1<<20), -1))
			}
		case sim.Challenge:
			if isBool && bytes.EqualFold(key, keySolved) {
				req.Solved = boolVal
			}
		}

		i = skipWS(b, i)
		if i >= len(b) {
			return false
		}
		switch b[i] {
		case ',':
			i = skipWS(b, i+1)
		case '}':
			return skipWS(b, i+1) == len(b)
		default:
			return false
		}
	}
}

func skipWS(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return i
}

/*
scanString membaca string JSON mulai dari tanda kutip di b[i]. Isi yang
dikembalikan masih mentah (escape tidak diurai).
*/
func scanString(b []byte, i int) (raw []byte, next int, ok bool) {
	if i >= len(b) || b[i] != '"' {
		return nil, i, false
	}
	start := i + 1
	for j := start; j < len(b); j++ {
		switch b[j] {
		case '\\':
			j++
		case '"':
			return b[start:j], j + 1, true
		}
	}
	return nil, len(b), false
}

/*
scanInt membaca bilangan bulat JSON. Pecahan dan eksponen ditolak karena
tidak ada field yang membutuhkannya.
*/
func scanInt(b []byte, i int) (v int64, next int, ok bool) {
	neg := b[i] == '-'
	if neg {
		i++
	}
	start := i
	for i < len(b) && b[i] >= '0' && b[i] <= '9' {
		if v < 1<<40 {
			v = v*10 + int64(b[i]-'0')
		}
		i++
	}
	if i == start || (i < len(b) && (b[i] == '.' || b[i] == 'e' || b[i] == 'E')) {
		return 0, i, false
	}
	if neg {
		v = -v
	}
	return v, i, true
}

func clampU16(v int64) uint16 { return uint16(max(min(v, 1<<16-1), 0)) }
