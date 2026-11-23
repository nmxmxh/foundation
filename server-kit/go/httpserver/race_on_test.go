//go:build race

package httpserver

// raceDetectorEnabled reports whether this test binary was built with -race.
//
// Memory budgets must not be asserted under the race detector.
// The detector adds shadow memory and makes goroutine stacks larger.
// An idle socket measures far above its production cost in this mode.
const raceDetectorEnabled = true
