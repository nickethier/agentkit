//go:build race

package codeexec_test

// raceEnabled reports a -race build, where instrumented QuickJS is too slow
// for tests that move hundreds of MiB through the VM.
const raceEnabled = true
