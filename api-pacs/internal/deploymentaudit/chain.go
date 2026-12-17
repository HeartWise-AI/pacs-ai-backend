package deploymentaudit

import (
	"encoding/json"
	"fmt"
)

// ChainBreak describes the first sealed document that fails verification.
type ChainBreak struct {
	Index  int
	Seq    int64
	Reason string
}

// GenesisPrevHash is the previous-hash of the first sealed document for a site.
const GenesisPrevHash = "0000000000000000000000000000000000000000000000000000000000000000"

// VerifyDocuments checks per-site hash-chain continuity over sealed documents
// ordered by chain.seq. It detects tampering and missing sequences. It does
// not prove that the last document is the current tip of the durable chain
// (no tail anchor against deployment_audit_chain.last_hash).
func VerifyDocuments(documents [][]byte) (*ChainBreak, error) {
	var previousHash string
	var previousSeq int64
	for index, raw := range documents {
		var doc Document
		if err := json.Unmarshal(raw, &doc); err != nil {
			return &ChainBreak{Index: index, Reason: "invalid document json"}, nil
		}
		if doc.Chain.Seq <= 0 {
			return &ChainBreak{Index: index, Seq: doc.Chain.Seq, Reason: "missing chain sequence"}, nil
		}
		if index == 0 {
			if doc.Chain.PrevHash == "" {
				return &ChainBreak{Index: index, Seq: doc.Chain.Seq, Reason: "missing previous hash"}, nil
			}
			if doc.Chain.PrevHash != GenesisPrevHash {
				return &ChainBreak{Index: index, Seq: doc.Chain.Seq, Reason: "genesis previous hash is not all zeros"}, nil
			}
		} else if doc.Chain.Seq != previousSeq+1 {
			return &ChainBreak{
				Index: index, Seq: doc.Chain.Seq,
				Reason: fmt.Sprintf("missing sequence: want %d got %d", previousSeq+1, doc.Chain.Seq),
			}, nil
		} else if doc.Chain.PrevHash != previousHash {
			return &ChainBreak{Index: index, Seq: doc.Chain.Seq, Reason: "previous hash mismatch"}, nil
		}
		want, err := HashDocument(raw)
		if err != nil {
			return &ChainBreak{Index: index, Seq: doc.Chain.Seq, Reason: err.Error()}, nil
		}
		if doc.Chain.Hash == "" {
			return &ChainBreak{Index: index, Seq: doc.Chain.Seq, Reason: "missing hash"}, nil
		}
		if doc.Chain.Hash != want {
			return &ChainBreak{Index: index, Seq: doc.Chain.Seq, Reason: "hash mismatch"}, nil
		}
		previousHash = doc.Chain.Hash
		previousSeq = doc.Chain.Seq
	}
	return nil, nil
}
