package deploymentaudit

import (
	"encoding/json"
	"strings"
	"testing"
)

func sealedPair(t *testing.T) ([]byte, []byte) {
	t.Helper()
	first, err := BuildDocument(testDraft())
	if err != nil {
		t.Fatal(err)
	}
	raw1, err := Seal(&first, 1, strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	secondDraft := testDraft()
	secondDraft.EventID = "22222222-2222-4222-8222-222222222222"
	secondDraft.OperationSeq = 2
	secondDraft.Outcome = "RUNNING"
	second, err := BuildDocument(secondDraft)
	if err != nil {
		t.Fatal(err)
	}
	raw2, err := Seal(&second, 2, first.Chain.Hash)
	if err != nil {
		t.Fatal(err)
	}
	return raw1, raw2
}

func TestVerifyDocumentsAcceptsIntactChain(t *testing.T) {
	raw1, raw2 := sealedPair(t)
	if brk, err := VerifyDocuments([][]byte{raw1, raw2}); err != nil || brk != nil {
		t.Fatalf("break=%v err=%v", brk, err)
	}
}

func TestVerifyDocumentsRejectsNonGenesisPrevHash(t *testing.T) {
	draft := testDraft()
	doc, err := BuildDocument(draft)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := Seal(&doc, 1, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	brk, err := VerifyDocuments([][]byte{raw})
	if err != nil {
		t.Fatal(err)
	}
	if brk == nil || !strings.Contains(brk.Reason, "genesis") {
		t.Fatalf("break=%v", brk)
	}
}

func TestVerifyDocumentsDetectsTampering(t *testing.T) {
	raw1, raw2 := sealedPair(t)
	var doc Document
	if err := json.Unmarshal(raw2, &doc); err != nil {
		t.Fatal(err)
	}
	doc.Outcome = "TAMPERED"
	tampered, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	brk, err := VerifyDocuments([][]byte{raw1, tampered})
	if err != nil {
		t.Fatal(err)
	}
	if brk == nil || brk.Reason != "hash mismatch" {
		t.Fatalf("break=%v", brk)
	}
}

func TestVerifyDocumentsDetectsMissingSequence(t *testing.T) {
	raw1, _ := sealedPair(t)
	thirdDraft := testDraft()
	thirdDraft.EventID = "33333333-3333-4333-8333-333333333333"
	thirdDraft.OperationSeq = 3
	third, err := BuildDocument(thirdDraft)
	if err != nil {
		t.Fatal(err)
	}
	var first Document
	if err := json.Unmarshal(raw1, &first); err != nil {
		t.Fatal(err)
	}
	raw3, err := Seal(&third, 3, first.Chain.Hash)
	if err != nil {
		t.Fatal(err)
	}
	brk, err := VerifyDocuments([][]byte{raw1, raw3})
	if err != nil {
		t.Fatal(err)
	}
	if brk == nil || !strings.Contains(brk.Reason, "missing sequence") {
		t.Fatalf("break=%v", brk)
	}
}
