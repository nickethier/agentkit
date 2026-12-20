package state_test

import (
	"testing"

	"github.com/nickethier/agentkit/state"
	"github.com/nickethier/agentkit/state/statetest"
)

func TestMemoryConformance(t *testing.T) {
	statetest.Run(t, func(t *testing.T) state.Provider { return state.NewMemory() })
}
