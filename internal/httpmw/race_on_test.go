//go:build race

package httpmw_test

// Dengan -race, sync.Pool sengaja membuang sebagian Put, jadi hitungan alokasi tidak bermakna.
const raceEnabled = true
