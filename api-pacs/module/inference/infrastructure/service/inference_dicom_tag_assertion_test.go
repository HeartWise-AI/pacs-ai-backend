package service

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/inputlimits"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

const (
	dicomTagStudyUID  = "1.2.840.113619.2.55"
	dicomTagSeriesUID = "1.2.840.113619.2.55.1"
	dicomTagGoodSOP   = "1.2.840.113619.2.55.1.1"
	dicomTagBadSOP    = "1.2.840.113619.2.55.1.2"
	dicomTagCTClass   = "1.2.840.10008.5.1.4.1.1.2"
)

// qidoElement is one DICOM JSON element as Orthanc's DICOMweb encoder writes
// it: an uppercase tag, vr, and Value. A nil value omits Value, which is how
// an empty or absent element is represented when the tag object itself remains.
func qidoElement(vr string, value []interface{}) map[string]interface{} {
	element := map[string]interface{}{"vr": vr}
	if value != nil {
		element["Value"] = value
	}
	return element
}

func qidoInstance(tags map[string]map[string]interface{}) map[string]interface{} {
	instance := map[string]interface{}{}
	for tag, element := range tags {
		instance[tag] = element
	}
	return instance
}

func usableQIDOInstance(sopInstanceUID string, instanceNumber float64) map[string]interface{} {
	return qidoInstance(map[string]map[string]interface{}{
		"00080016": qidoElement("UI", []interface{}{dicomTagCTClass}),
		"00080018": qidoElement("UI", []interface{}{sopInstanceUID}),
		"0020000D": qidoElement("UI", []interface{}{dicomTagStudyUID}),
		"0020000E": qidoElement("UI", []interface{}{dicomTagSeriesUID}),
		"00200011": qidoElement("IS", []interface{}{float64(1)}),
		"00200013": qidoElement("IS", []interface{}{instanceNumber}),
	})
}

// decodeQIDOInstances applies the same encoding/json decode as
// OrthancAPI.GetDICOMWebSeriesInstances.
func decodeQIDOInstances(t *testing.T, instances []map[string]interface{}) []map[string]interface{} {
	t.Helper()
	raw, err := json.Marshal(instances)
	require.NoError(t, err)
	var decoded []map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &decoded))
	return decoded
}

type dicomTagModelAPI struct {
	dockerInferenceTypes.DockerInferenceAPIInterface
	tags []string
}

func (api *dicomTagModelAPI) GetModelInfo(context.Context, string) (dockerInferenceTypes.GetModelInfoResponse, error) {
	response := dockerInferenceTypes.GetModelInfoResponse{}
	response.Data.DicomUploadMin = 1
	response.Data.DicomUploadMax = 1
	response.Data.SupportedDicomTags = api.tags
	return response, nil
}

type dicomTagOrthancAPI struct {
	orthancAPITypes.OrthancAPIInterface
	mu        sync.Mutex
	instances []map[string]interface{}
	study     string
	series    string
}

func (api *dicomTagOrthancAPI) GetDICOMWebSeriesInstances(_ context.Context, studyInstanceUID, seriesInstanceUID string, _ int) ([]map[string]interface{}, error) {
	api.mu.Lock()
	api.study = studyInstanceUID
	api.series = seriesInstanceUID
	api.mu.Unlock()
	return api.instances, nil
}

func (api *dicomTagOrthancAPI) RetrieveDICOMWebInstanceFile(context.Context, string, string, string, inputlimits.ReadBudget) ([]byte, error) {
	return []byte("dicom"), nil
}

func (api *dicomTagOrthancAPI) RetrieveDICOMWebInstanceMetadata(context.Context, string, string, string, inputlimits.ReadBudget) ([]map[string]interface{}, error) {
	return []map[string]interface{}{
		{"00081030": qidoElement("LO", []interface{}{"synthetic"})},
	}, nil
}

func (api *dicomTagOrthancAPI) queriedStudy() (string, string) {
	api.mu.Lock()
	defer api.mu.Unlock()
	return api.study, api.series
}

func predictDICOMTags(t *testing.T, supportedTags []string, instances []map[string]interface{}) (error, string, string) {
	t.Helper()
	orthanc := &dicomTagOrthancAPI{instances: decodeQIDOInstances(t, instances)}
	service := &InferenceCommandService{
		InferenceQueryRepositoryInterface: &retrievedSeriesQueryRepository{},
		DockerSDKInterface:                &retrievedSeriesDockerSDK{},
		DockerInferenceAPIInterface:       &dicomTagModelAPI{tags: supportedTags},
		OrthancAPIInterface:               orthanc,
		OrthancCommandServiceInterface:    completeExamGate(),
		TenantStudies:                     retrievedTenantStudies{"tenant-a": {dicomTagStudyUID}},
	}
	_, _, err := service.GenerateInferenceModelPredictRequest(
		context.Background(),
		"tenant-a",
		"container-a",
		serviceTypes.PredictInferenceModel{
			StudyInstanceUID:   dicomTagStudyUID,
			SeriesInstanceUIDs: []string{dicomTagSeriesUID},
		},
	)
	study, series := orthanc.queriedStudy()
	return err, study, series
}

func TestGeneratePredictRequestAcceptsOrthancQIDOInstance(t *testing.T) {
	for _, supportedTags := range [][]string{{"*"}, {"00081030"}} {
		err, study, series := predictDICOMTags(t, supportedTags, []map[string]interface{}{
			usableQIDOInstance(dicomTagGoodSOP, 1),
		})
		require.NoError(t, err)
		require.Equal(t, dicomTagStudyUID, study)
		require.Equal(t, dicomTagSeriesUID, series)
	}
}

func TestGeneratePredictRequestRejectsMalformedDICOMTags(t *testing.T) {
	good := usableQIDOInstance(dicomTagGoodSOP, 1)
	bad := usableQIDOInstance(dicomTagBadSOP, 2)

	cases := []struct {
		name   string
		mutate func(map[string]interface{})
	}{
		{name: "omitted series number", mutate: func(instance map[string]interface{}) { delete(instance, "00200011") }},
		{name: "omitted sop instance uid", mutate: func(instance map[string]interface{}) { delete(instance, "00080018") }},
		{name: "omitted sop class uid", mutate: func(instance map[string]interface{}) { delete(instance, "00080016") }},
		{name: "series number without value", mutate: func(instance map[string]interface{}) {
			instance["00200011"] = qidoElement("IS", nil)
		}},
		{name: "series number empty value", mutate: func(instance map[string]interface{}) {
			instance["00200011"] = qidoElement("IS", []interface{}{})
		}},
		{name: "series number null value", mutate: func(instance map[string]interface{}) {
			instance["00200011"] = qidoElement("IS", []interface{}{nil})
		}},
		{name: "series number string value", mutate: func(instance map[string]interface{}) {
			instance["00200011"] = qidoElement("IS", []interface{}{"1"})
		}},
		{name: "sop instance uid numeric value", mutate: func(instance map[string]interface{}) {
			instance["00080018"] = qidoElement("UI", []interface{}{float64(1)})
		}},
		{name: "sop instance uid null value", mutate: func(instance map[string]interface{}) {
			instance["00080018"] = qidoElement("UI", []interface{}{nil})
		}},
		{name: "sop class uid without value", mutate: func(instance map[string]interface{}) {
			instance["00080016"] = qidoElement("UI", nil)
		}},
		{name: "sop class uid null value", mutate: func(instance map[string]interface{}) {
			instance["00080016"] = qidoElement("UI", []interface{}{nil})
		}},
		{name: "instance number null value", mutate: func(instance map[string]interface{}) {
			instance["00200013"] = qidoElement("IS", []interface{}{nil})
		}},
		{name: "instance number string value", mutate: func(instance map[string]interface{}) {
			instance["00200013"] = qidoElement("IS", []interface{}{"1"})
		}},
	}

	for _, mode := range []struct {
		name string
		tags []string
	}{
		{name: "images", tags: []string{"*"}},
		{name: "metadata", tags: []string{"00081030"}},
	} {
		for _, tc := range cases {
			t.Run(mode.name+"/"+tc.name, func(t *testing.T) {
				malformed := map[string]interface{}{}
				for tag, element := range bad {
					malformed[tag] = element
				}
				tc.mutate(malformed)

				err, study, series := predictDICOMTags(t, mode.tags, []map[string]interface{}{good, malformed})
				require.Error(t, err)
				require.NotEqual(t, apiError.StudyNotAvailableLocally, err.Error())
				require.Equal(t, dicomTagStudyUID, study)
				require.Equal(t, dicomTagSeriesUID, series)
			})
		}
	}
}
