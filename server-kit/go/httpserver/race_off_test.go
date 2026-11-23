//go:build !race

package httpserver

// raceDetectorEnabled reports whether this test binary was built with -race.
// See race_on_test.go for why the memory budget skips that mode.
const raceDetectorEnabled = false
