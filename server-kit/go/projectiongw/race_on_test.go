//go:build race

package projectiongw

// raceDetectorEnabled reports whether this test binary was built with -race.
// The detector drains sync.Pool caches, so pooled allocation budgets are not
// asserted in that mode.
const raceDetectorEnabled = true
