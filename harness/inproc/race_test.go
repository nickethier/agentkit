//go:build race

package inproc_test

// raceEnabled reports a -race build, where instrumented QuickJS makes the
// crash matrix's thousands of script runs too slow.
const raceEnabled = true
