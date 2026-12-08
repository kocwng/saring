// Package warset membaca daftar seed war dari flag, misalnya "1-8" atau "1,3,5-7".
package warset

import (
	"fmt"
	"strconv"
	"strings"
)

// Parse mengubah "1-8" atau "1,3,5-7" menjadi daftar seed berurutan.
func Parse(s string) ([]int64, error) {
	var out []int64
	for _, part := range strings.Split(s, ",") {
		lo, hi, isRange := strings.Cut(strings.TrimSpace(part), "-")
		a, err := strconv.ParseInt(lo, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("war %q: %w", part, err)
		}
		b := a
		if isRange {
			if b, err = strconv.ParseInt(hi, 10, 64); err != nil {
				return nil, fmt.Errorf("war %q: %w", part, err)
			}
		}
		if b < a {
			return nil, fmt.Errorf("war %q: range terbalik", part)
		}
		for i := a; i <= b; i++ {
			out = append(out, i)
		}
	}
	return out, nil
}
