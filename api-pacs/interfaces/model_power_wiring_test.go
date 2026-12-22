package interfaces

import "testing"

// Every service shares one model power service, whatever is built first.
func TestEveryInferenceServiceKnowsTheModelPower(t *testing.T) {
	query := (&kernel{}).inferenceQueryServiceContainer()
	command := InferenceCommandServiceDI()
	if query.ModelPower == nil || command.ModelPower == nil {
		t.Fatal("a service without model power would report or stop models blindly")
	}
	if query.ModelPower != any((&kernel{}).modelWakeContainer()) || command.ModelPower != any((&kernel{}).modelWakeContainer()) {
		t.Fatal("the services must share one instance")
	}
}
