package medlog

import "testing"

func TestBindActivationOntoSourceTrusted(t *testing.T) {
	source := Source{ModelName: "display", ModelVersion: "0.0.0"}
	BindActivationOntoSource(&source, ActivationBinding{
		ActivationID: "act-1", ActivationSeq: 3, RegistrationID: "reg-1",
		OperationID: "op-1", Generation: 3, CatalogVersionID: "cat-1",
		ImageDigest: "sha256:abc", ModelName: "DeepCORO", ModelVersion: "1.2.0",
		Provenance: ActivationProvenanceTrusted,
	})
	if source.Local[LocalActivationID] != "act-1" {
		t.Fatalf("activation id: %#v", source.Local[LocalActivationID])
	}
	if source.Local[LocalActivationSeq] != int64(3) {
		t.Fatalf("activation seq: %#v", source.Local[LocalActivationSeq])
	}
	if source.Local[LocalActivationProvenance] != ActivationProvenanceTrusted {
		t.Fatalf("provenance: %#v", source.Local[LocalActivationProvenance])
	}
	if source.ModelName != "DeepCORO" || source.ModelVersion != "1.2.0" {
		t.Fatalf("model identity: %s %s", source.ModelName, source.ModelVersion)
	}
	if source.Local[LocalRegistrationID] != "reg-1" || source.Local[LocalImageDigest] != "sha256:abc" {
		t.Fatalf("supporting fields: %#v", source.Local)
	}
}

func TestBindActivationOntoSourceUnknownDoesNotInvent(t *testing.T) {
	source := Source{ModelName: "display"}
	BindActivationOntoSource(&source, ActivationBinding{Provenance: ActivationProvenanceUnknown})
	if source.Local[LocalActivationProvenance] != ActivationProvenanceUnknown {
		t.Fatalf("provenance: %#v", source.Local)
	}
	if _, ok := source.Local[LocalActivationID]; ok {
		t.Fatalf("invented activation id: %#v", source.Local)
	}
	if source.ModelName != "display" {
		t.Fatalf("model name changed: %s", source.ModelName)
	}
}

func TestBindActivationOntoSourceEmptyDefaultsToUnknown(t *testing.T) {
	source := Source{}
	BindActivationOntoSource(&source, ActivationBinding{})
	if ActivationProvenanceFromLocal(source.Local) != ActivationProvenanceUnknown {
		t.Fatalf("expected unknown, got %#v", source.Local)
	}
	if ActivationIDFromLocal(source.Local) != "" {
		t.Fatalf("invented id: %q", ActivationIDFromLocal(source.Local))
	}
}
