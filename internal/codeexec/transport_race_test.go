//go:build race

package codeexec

import "time"

// Instrumented pure-Go QuickJS needs extra time for large-value fixtures only.
const transportLargeFixtureTimeout = 10 * time.Second
