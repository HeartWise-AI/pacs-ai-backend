package medlog

import "testing"

// Direct language-model calls logged by the cardio-agent proxy (run_id llm-<uuid>,
// output_ref pointing at the proxy's own record) must be accepted by the intake.
func TestIntakeAcceptsDirectLLMCallRuns(t *testing.T) {
	found := false
	for _, prefix := range producerRunPrefixes["cardio-agent"] {
		if prefix == "llm-" {
			found = true
		}
	}
	if !found {
		t.Fatalf("cardio-agent may not create llm- runs: %v", producerRunPrefixes["cardio-agent"])
	}
	if !intakeRefSystems[SystemLLMCall] {
		t.Fatalf("output_ref system %s not allowed", SystemLLMCall)
	}
	if !codePattern.MatchString("direct-llm") {
		t.Fatal("trigger code direct-llm does not match the code pattern")
	}
}
