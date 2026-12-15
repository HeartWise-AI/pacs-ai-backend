package medlog

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func sealedChain(t *testing.T, n int) [][]byte {
	t.Helper()
	prev := GenesisHash
	var out [][]byte
	for i := 1; i <= n; i++ {
		document := validDocument()
		document.EventID = fmt.Sprintf("6f1c1b7e-8d4e-4a51-9a1e-%012d", i)
		document.EventTime = FormatTime(testNow.Add(time.Duration(i) * time.Second))
		document.Timestamp = document.EventTime
		raw, err := Seal(&document, int64(i), prev)
		if err != nil {
			t.Fatal(err)
		}
		prev = document.Chain.Hash
		out = append(out, raw)
	}
	return out
}

func verifyAll(documents [][]byte) error {
	verifier := NewVerifier(0, GenesisHash)
	for _, raw := range documents {
		if err := verifier.Add(raw); err != nil {
			return err
		}
	}
	return nil
}

func TestChainVerifies(t *testing.T) {
	documents := sealedChain(t, 5)
	if err := verifyAll(documents); err != nil {
		t.Fatal(err)
	}
}

func TestChainSurvivesReformatting(t *testing.T) {
	// Postgres jsonb and Elasticsearch may reorder keys and change spacing.
	documents := sealedChain(t, 3)
	for i, raw := range documents {
		var value map[string]any
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatal(err)
		}
		reformatted, _ := json.MarshalIndent(value, "", "   ")
		documents[i] = reformatted
	}
	if err := verifyAll(documents); err != nil {
		t.Fatalf("reformatted chain does not verify: %v", err)
	}
}

func TestChainDetectsTampering(t *testing.T) {
	var chainBreak *ChainBreak

	changed := sealedChain(t, 4)
	changed[2] = []byte(strings.Replace(string(changed[2]), `"completed"`, `"failed"`, 1))
	if err := verifyAll(changed); !errors.As(err, &chainBreak) || chainBreak.Seq != 3 {
		t.Fatalf("changed event not detected: %v", err)
	}

	dropped := sealedChain(t, 4)
	dropped = append(dropped[:1], dropped[2:]...)
	if err := verifyAll(dropped); !errors.As(err, &chainBreak) || chainBreak.Seq != 2 {
		t.Fatalf("dropped event not detected: %v", err)
	}

	swapped := sealedChain(t, 4)
	swapped[1], swapped[2] = swapped[2], swapped[1]
	if err := verifyAll(swapped); err == nil {
		t.Fatal("reordered events not detected")
	}

	// Recomputing the hash of a changed event still breaks the next link.
	rehashed := sealedChain(t, 3)
	var document Document
	_ = json.Unmarshal(rehashed[1], &document)
	document.Status.Code = "failed"
	raw, _ := Seal(&document, document.Chain.Seq, document.Chain.PrevHash)
	rehashed[1] = raw
	if err := verifyAll(rehashed); !errors.As(err, &chainBreak) || chainBreak.Seq != 3 {
		t.Fatalf("re-hashed change not detected at the next event: %v", err)
	}
}
