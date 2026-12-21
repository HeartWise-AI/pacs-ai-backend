package entity

import "testing"

func TestModelPowerTransitionTable(t *testing.T) {
	allowed := map[[2]ModelPower]bool{
		{ModelPowerSleeping, ModelPowerWaking}:       true,
		{ModelPowerSleeping, ModelPowerRunning}:      true,
		{ModelPowerWaking, ModelPowerRunning}:        true,
		{ModelPowerWaking, ModelPowerUnavailable}:    true,
		{ModelPowerWaking, ModelPowerSleeping}:       true,
		{ModelPowerRunning, ModelPowerIdleStopping}:  true,
		{ModelPowerRunning, ModelPowerSleeping}:      true,
		{ModelPowerIdleStopping, ModelPowerSleeping}: true,
		{ModelPowerIdleStopping, ModelPowerRunning}:  true,
		{ModelPowerUnavailable, ModelPowerSleeping}:  true,
	}
	states := append([]ModelPower{"", "RUNNING"}, ModelPowers...)
	for _, from := range states {
		for _, to := range states {
			if got := from.CanTransitionTo(to); got != allowed[[2]ModelPower{from, to}] {
				t.Errorf("%q -> %q: got %v", from, to, got)
			}
		}
	}
}
