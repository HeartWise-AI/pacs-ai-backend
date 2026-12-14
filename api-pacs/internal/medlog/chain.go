package medlog

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// canonical returns the document as JSON with sorted keys, numbers kept as
// written and chain.hash left out. The hash covers everything else, including
// chain.seq and chain.prev_hash, so reordering or dropping events breaks it.
func canonical(raw []byte) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value map[string]any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	chain, ok := value["chain"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("medlog: document has no chain")
	}
	delete(chain, "hash")
	// encoding/json writes map keys in sorted order.
	return json.Marshal(value)
}

// HashDocument computes chain.hash of a stored document (raw JSON):
// SHA-256 over prev_hash + "\n" + canonical JSON.
func HashDocument(raw []byte) (string, error) {
	body, err := canonical(raw)
	if err != nil {
		return "", err
	}
	var prev struct {
		Chain struct {
			PrevHash string `json:"prev_hash"`
		} `json:"chain"`
	}
	if err := json.Unmarshal(raw, &prev); err != nil {
		return "", err
	}
	sum := sha256.New()
	sum.Write([]byte(prev.Chain.PrevHash))
	sum.Write([]byte("\n"))
	sum.Write(body)
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// Seal sets the chain fields of document and returns its stored JSON.
func Seal(document *Document, seq int64, prevHash string) ([]byte, error) {
	document.Chain = Chain{Seq: seq, PrevHash: prevHash}
	raw, err := json.Marshal(document)
	if err != nil {
		return nil, err
	}
	hash, err := HashDocument(raw)
	if err != nil {
		return nil, err
	}
	document.Chain.Hash = hash
	return json.Marshal(document)
}

// ChainReport is the result of VerifyChain.
type ChainReport struct {
	Events   int
	FirstSeq int64
	LastSeq  int64
	LastHash string
}

// ChainBreak describes the first event that does not verify.
type ChainBreak struct {
	Seq    int64
	Reason string
}

func (b *ChainBreak) Error() string {
	return fmt.Sprintf("medlog: chain broken at seq %d: %s", b.Seq, b.Reason)
}

// Verifier checks a tenant's chain one stored document at a time, in chain
// order. Start it with the previous head to verify a slice of the chain, or
// with GenesisHash and seq 0 to verify from the start.
type Verifier struct {
	prevHash string
	nextSeq  int64
	report   ChainReport
}

// NewVerifier starts after the event with seq lastSeq and hash lastHash
// (0 and GenesisHash for the whole chain).
func NewVerifier(lastSeq int64, lastHash string) *Verifier {
	return &Verifier{prevHash: lastHash, nextSeq: lastSeq + 1}
}

// Add checks the next document.
func (v *Verifier) Add(raw []byte) error {
	var document struct {
		Chain Chain `json:"chain"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		return &ChainBreak{Seq: v.nextSeq, Reason: "unreadable document"}
	}
	chain := document.Chain
	if chain.Seq != v.nextSeq {
		return &ChainBreak{Seq: v.nextSeq, Reason: fmt.Sprintf("found seq %d (missing or reordered event)", chain.Seq)}
	}
	if chain.PrevHash != v.prevHash {
		return &ChainBreak{Seq: chain.Seq, Reason: "prev_hash does not match the previous event"}
	}
	hash, err := HashDocument(raw)
	if err != nil {
		return &ChainBreak{Seq: chain.Seq, Reason: err.Error()}
	}
	if hash != chain.Hash {
		return &ChainBreak{Seq: chain.Seq, Reason: "hash does not match the content (event changed)"}
	}
	if v.report.Events == 0 {
		v.report.FirstSeq = chain.Seq
	}
	v.report.Events++
	v.report.LastSeq = chain.Seq
	v.report.LastHash = chain.Hash
	v.prevHash = chain.Hash
	v.nextSeq++
	return nil
}

// Report returns what has been verified so far.
func (v *Verifier) Report() ChainReport { return v.report }
