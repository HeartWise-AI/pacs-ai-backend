package entity

import "testing"

func TestIngestionJobMovesEveryPair(t *testing.T) {
	const running, stopped, paused = InferenceIngestionJobStatusRunning, InferenceIngestionJobStatusStopped, InferenceIngestionJobStatusPausedForDeploy
	allowed := map[[2]InferenceIngestionJobStatus]bool{
		{running, stopped}: true, {stopped, running}: true,
		{running, paused}: true, {stopped, paused}: true,
		{paused, running}: true, {paused, stopped}: true,
	}
	statuses := []InferenceIngestionJobStatus{running, stopped, paused, "", "UNKNOWN"}
	for _, from := range statuses {
		for _, to := range statuses {
			if got, want := from.CanMoveTo(to), allowed[[2]InferenceIngestionJobStatus{from, to}]; got != want {
				t.Errorf("%q -> %q = %v, want %v", from, to, got, want)
			}
		}
	}
	if paused.Public() != stopped || running.Public() != running {
		t.Error("clients must see a paused job as stopped")
	}
}
