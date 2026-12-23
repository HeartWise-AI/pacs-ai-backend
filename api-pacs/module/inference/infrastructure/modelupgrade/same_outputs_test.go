package modelupgrade

import (
	"testing"

	"github.com/stretchr/testify/require"

	api "api-pacs/infrastructures/providers/api/dockerinference/types"
	"api-pacs/module/inference/domain/entity"
)

func TestValidateCatalogCandidateComparesSameOutputsAs(t *testing.T) {
	served := func(version string) *api.SameOutputsAs {
		return &api.SameOutputsAs{Version: version, CheckedFor: "2.0.0"}
	}
	stored := func(version string) *entity.InferenceModelSameOutputs {
		return &entity.InferenceModelSameOutputs{Version: version, CheckedFor: "2.0.0"}
	}
	for name, test := range map[string]struct {
		served  *api.SameOutputsAs
		stored  *entity.InferenceModelSameOutputs
		refused bool
	}{
		"neither":         {},
		"equal":           {served: served("1.0.0"), stored: stored("1.0.0")},
		"other version":   {served: served("1.0.0"), stored: stored("1.0.1"), refused: true},
		"only the image":  {served: served("1.0.0"), refused: true},
		"only the record": {stored: stored("1.0.0"), refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			info := validCandidateModelInfo()
			provenance := registeredProvenance(info.Provenance)
			info.Provenance.SameOutputsAs = test.served
			provenance.SameOutputsAs = test.stored
			err := validateCatalogCandidate(
				entity.InferenceModelVersion{
					ModelID: info.ModelID, Version: info.Version, ImageReference: "heartwise/model:2.0.0",
					ImageDigest: testDigest, Provenance: provenance,
				},
				ValidatedCandidate{ImageReference: "heartwise/model:2.0.0", ImageDigest: testDigest, ModelInfo: info},
			)
			if test.refused {
				require.ErrorIs(t, err, ErrCandidateContract)
				require.ErrorContains(t, err, "sameOutputsAs")
				return
			}
			require.NoError(t, err)
		})
	}
}
