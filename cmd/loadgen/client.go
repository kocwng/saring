package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"saring/internal/replay"
)

/*
conn adalah client HTTP/1.1 mentah di atas satu koneksi keep-alive: request
ditulis dari byte yang sudah disusun, response dibaca dengan parser minimal
(status, Content-Length atau chunked, Connection: close). Sengaja tidak memakai
http.Client: Transport-nya mengalokasi cukup banyak per request dan memakai
goroutine tambahan per koneksi, padahal loadgen dan site berbagi 8 core yang
sama. Semakin murah client, semakin banyak CPU yang tersisa untuk server yang
diukur.
*/
type conn struct {
	addr string
	c    net.Conn
	br   *bufio.Reader
	buf  []byte
}

func dial(addr string) (*conn, error) {
	c := &conn{addr: addr, buf: make([]byte, 0, 1024)}
	return c, c.redial()
}

func (c *conn) redial() error {
	if c.c != nil {
		c.c.Close()
	}
	nc, err := net.DialTimeout("tcp", c.addr, 5*time.Second)
	if err != nil {
		c.c = nil
		return err
	}
	c.c = nc
	if c.br == nil {
		c.br = bufio.NewReaderSize(nc, 8192)
	} else {
		c.br.Reset(nc)
	}
	return nil
}

func (c *conn) Close() {
	if c.c != nil {
		c.c.Close()
	}
}

/*
do mengirim satu request dan mengembalikan kode status. Kalau koneksi
putus, request dicoba sekali lagi di koneksi baru.
*/
func (c *conn) do(rec *replay.Record) (int, error) {
	c.buf = replay.AppendHTTP(c.buf[:0], rec)
	for attempt := 0; ; attempt++ {
		if c.c == nil {
			if err := c.redial(); err != nil {
				return 0, err
			}
		}
		code, keep, err := c.roundTrip()
		if err == nil {
			if !keep {
				c.c.Close()
				c.c = nil
			}
			return code, nil
		}
		c.c.Close()
		c.c = nil
		if attempt > 0 {
			return 0, err
		}
	}
}

var (
	hContentLength = []byte("content-length:")
	hTransferEnc   = []byte("transfer-encoding:")
	hConnection    = []byte("connection:")
)

func (c *conn) roundTrip() (code int, keep bool, err error) {
	c.c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.c.Write(c.buf); err != nil {
		return 0, false, err
	}
	line, err := c.br.ReadSlice('\n')
	if err != nil {
		return 0, false, err
	}
	if len(line) < 12 || !bytes.HasPrefix(line, []byte("HTTP/1.")) {
		return 0, false, fmt.Errorf("status line %q", line)
	}
	code, err = strconv.Atoi(string(line[9:12]))
	if err != nil {
		return 0, false, err
	}
	length, chunked, keep := -1, false, true
	for {
		line, err := c.br.ReadSlice('\n')
		if err != nil {
			return 0, false, err
		}
		if len(line) <= 2 {
			break
		}
		v := bytes.TrimSpace(line[bytes.IndexByte(line, ':')+1:])
		switch {
		case hasPrefixFold(line, hContentLength):
			if length, err = strconv.Atoi(string(v)); err != nil {
				return 0, false, err
			}
		case hasPrefixFold(line, hTransferEnc):
			chunked = bytes.EqualFold(v, []byte("chunked"))
		case hasPrefixFold(line, hConnection):
			keep = !bytes.EqualFold(v, []byte("close"))
		}
	}
	switch {
	case code == 204 || code == 304:
	case chunked:
		err = c.discardChunked()
	case length >= 0:
		_, err = c.br.Discard(length)
	default:
		return 0, false, errors.New("response tanpa panjang")
	}
	return code, keep, err
}

func (c *conn) discardChunked() error {
	for {
		line, err := c.br.ReadSlice('\n')
		if err != nil {
			return err
		}
		hex := bytes.TrimSpace(line)
		if i := bytes.IndexByte(hex, ';'); i >= 0 {
			hex = hex[:i]
		}
		n, err := strconv.ParseInt(string(hex), 16, 64)
		if err != nil {
			return err
		}
		if n == 0 {
			for { // trailer sampai baris kosong
				line, err := c.br.ReadSlice('\n')
				if err != nil {
					return err
				}
				if len(line) <= 2 {
					return nil
				}
			}
		}
		if _, err := c.br.Discard(int(n) + 2); err != nil {
			return err
		}
	}
}

func hasPrefixFold(s, prefix []byte) bool {
	return len(s) >= len(prefix) && bytes.EqualFold(s[:len(prefix)], prefix)
}
