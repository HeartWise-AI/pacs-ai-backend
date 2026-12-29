package service

import (
	"os"
	"testing"
)

// The tests of this package written before the exam completeness gate
// describe an exam by "stored or not" (their Orthanc fakes answer
// FindLocalResources only). They run with the gate's switch off, which is
// the decision they were written against; exam_completeness_gate_test.go
// turns the gate on and covers every path through it.
func TestMain(m *testing.M) {
	if _, set := os.LookupEnv("EXAM_COMPLETE_GATE_ENABLED"); !set {
		os.Setenv("EXAM_COMPLETE_GATE_ENABLED", "false")
	}
	os.Exit(m.Run())
}
