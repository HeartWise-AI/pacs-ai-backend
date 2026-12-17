package medlog

import (
	"errors"
	"testing"
)

func TestParseDeploymentWriterSelectionDefaultsToA5(t *testing.T) {
	got, err := ParseDeploymentWriterSelection("")
	if err != nil || got != WriterA5 {
		t.Fatalf("got=%q err=%v", got, err)
	}
	got, err = ParseDeploymentWriterSelection("A5")
	if err != nil || got != WriterA5 {
		t.Fatalf("got=%q err=%v", got, err)
	}
}

func TestParseDeploymentWriterSelectionMedLog(t *testing.T) {
	got, err := ParseDeploymentWriterSelection("medlog")
	if err != nil || got != WriterMedLog {
		t.Fatalf("got=%q err=%v", got, err)
	}
}

func TestParseDeploymentWriterSelectionRejectsUnknown(t *testing.T) {
	_, err := ParseDeploymentWriterSelection("dual")
	if !errors.Is(err, ErrWriterMisconfigured) {
		t.Fatalf("err=%v", err)
	}
	_, err = ParseDeploymentWriterSelection("a5,medlog")
	if !errors.Is(err, ErrWriterMisconfigured) {
		t.Fatalf("err=%v", err)
	}
}
