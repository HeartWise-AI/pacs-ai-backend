package entity

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRetiredModelsSetting(t *testing.T) {
	syntax := RetiredModel{Name: "CardioSyntax", Replacement: "DeepCORO-SYNTAX", Hidden: true}
	clip := RetiredModel{Name: "DeepCoro_CLIP_generic", Replacement: "DeepCORO-JEPA"}
	for setting, expected := range map[string][]RetiredModel{
		"":    nil,
		" , ": nil,
		"CardioSyntax=DeepCORO-SYNTAX:hidden,DeepCoro_CLIP_generic=DeepCORO-JEPA":              {syntax, clip},
		" CardioSyntax = DeepCORO-SYNTAX : HIDDEN , , DeepCoro_CLIP_generic = DeepCORO-JEPA ,": {syntax, clip},
		"CardioSyntax:hidden,DeepCoro_CLIP_generic=":                                           {{Name: "CardioSyntax", Hidden: true}, {Name: "DeepCoro_CLIP_generic"}},
		// Written otherwise: ignored, and the other entries stay as they are.
		"CardioSyntax=DeepCORO-SYNTAX:hiden,DeepCoro_CLIP_generic=DeepCORO-JEPA":                            {clip},
		"CardioSyntax=DeepCORO-SYNTAX:hidden:hidden,DeepCoro_CLIP_generic=DeepCORO-JEPA":                    {clip},
		"CardioSyntax:hidden=DeepCORO-SYNTAX,DeepCoro_CLIP_generic=DeepCORO-JEPA":                           {clip},
		"CardioSyntax=DeepCORO-SYNTAX=x,DeepCoro_CLIP_generic=DeepCORO-JEPA":                                {clip},
		"CardioSyntax=DeepCORO-SYNTAX:,:hidden,=DeepCORO-SYNTAX:hidden,DeepCoro_CLIP_generic=DeepCORO-JEPA": {clip},
	} {
		t.Setenv(RetiredModelsVariable, setting)
		require.Equal(t, expected, RetiredModels(), setting)
	}

	t.Setenv(RetiredModelsVariable, "CardioSyntax=DeepCORO-SYNTAX,cardiosyntax:hidden")
	require.False(t, ModelIsHidden("CardioSyntax"), "the first entry of a name counts")
	require.Empty(t, HiddenModelNames())
	t.Setenv(RetiredModelsVariable, "CardioSyntax=DeepCORO-SYNTAX:hidden,DeepCoro_CLIP_generic=DeepCORO-JEPA")
	require.True(t, ModelIsHidden(" cardiosyntax "))
	require.Equal(t, []string{"cardiosyntax"}, HiddenModelNames())
	for _, shown := range []string{"", "DeepCORO-SYNTAX", "DeepCoro_CLIP_generic", "CathEF-CLIP", "DeepRV-CLIP"} {
		require.False(t, ModelIsHidden(shown), shown)
	}
}

func TestARunIsShownWithoutItsHiddenModels(t *testing.T) {
	failed := InferenceIngestionProcessingRunOutcomePartialSuccess
	run := InferenceIngestionProcessingRun{ID: "r", Phase: InferenceIngestionProcessingRunPhaseTerminal, Outcome: &failed}
	hidden := InferenceIngestionProcessingJob{ModelName: "CardioSyntax", Status: InferenceIngestionProcessingJobStatusFailed}
	other := InferenceIngestionProcessingJob{ModelName: "DeepCORO-JEPA", Status: InferenceIngestionProcessingJobStatusCompleted}

	t.Setenv(RetiredModelsVariable, "")
	same, executions, shown := WithoutHiddenModels(run, []InferenceIngestionProcessingJob{hidden, other})
	require.True(t, shown)
	require.Equal(t, run, same)
	require.Len(t, executions, 2)

	t.Setenv(RetiredModelsVariable, "CardioSyntax=DeepCORO-SYNTAX:hidden")
	left, executions, shown := WithoutHiddenModels(run, []InferenceIngestionProcessingJob{hidden, other})
	require.True(t, shown)
	require.Equal(t, []InferenceIngestionProcessingJob{other}, executions)
	require.Equal(t, InferenceIngestionProcessingRunOutcomeSuccess, *left.Outcome)

	// Still running for the hidden model only: not unfinished.
	hidden.Status = InferenceIngestionProcessingJobStatusRunning
	open := InferenceIngestionProcessingRun{ID: "r", Phase: InferenceIngestionProcessingRunPhaseProcessing, AttentionRequired: true,
		AttentionReasons: InferenceIngestionProcessingRunAttentionReasons{{Code: InferenceIngestionProcessingRunAttentionQueueStale}}}
	left, _, _ = WithoutHiddenModels(open, []InferenceIngestionProcessingJob{hidden, other})
	require.Equal(t, InferenceIngestionProcessingRunPhaseTerminal, left.Phase)
	require.False(t, left.AttentionRequired)

	_, _, shown = WithoutHiddenModels(run, []InferenceIngestionProcessingJob{hidden})
	require.False(t, shown)
}
