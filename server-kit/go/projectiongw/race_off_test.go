//go:build !race

package projectiongw

// raceDetectorEnabled reports whether this test binary was built with -race.
// See race_on_test.go for why pooled allocation budgets skip that mode.
const raceDetectorEnabled = false
