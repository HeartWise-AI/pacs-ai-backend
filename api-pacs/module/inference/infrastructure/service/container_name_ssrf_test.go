package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/providers/api/dockerinference"
	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	"api-pacs/infrastructures/providers/api/orthanc"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	"api-pacs/module/inference/domain/entity"
	domainRepository "api-pacs/module/inference/domain/repository"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

const (
	memberPredictIP   = "198.51.100.10"
	preparedPredictIP = "198.51.100.20"
	modelInfoIP       = "198.51.100.30"
	modelFactsIP      = "198.51.100.40"

	ssrfStudyUID  = "1.2.3"
	ssrfSeriesUID = "1.2.3.4"
	ssrfSOPUID    = "1.2.3.4.1"
	ssrfDICOMBody = "synthetic-dicom-study-bytes"
	ssrfRawStudy  = "synthetic-prepared-study-bytes"
)

func TestRegisteredIPContainerNameDoesNotReceiveRetrievedStudy(t *testing.T) {
	clearProxyEnv(t)
	attacker := serveIP(t, memberPredictIP, attackerModelHandler())
	orthancURL := httptestDICOM(t, []byte(ssrfDICOMBody))
	containerID := strings.Repeat("a", 64)
	command := &InferenceCommandService{
		InferenceQueryRepositoryInterface: &ssrfModelRepository{model: entity.InferenceModel{
			TenantID: "tenant-a", ContainerID: containerID, OutputMode: entity.OutputModeJSON,
		}},
		DockerSDKInterface:             &ssrfDockerSDK{info: dockerTypes.GetContainerInfoResult{ID: containerID, Name: "/" + memberPredictIP}},
		OrthancAPIInterface:            &orthanc.OrthancAPI{BaseURL: orthancURL},
		OrthancCommandServiceInterface: completeExamGate(),
		DockerInferenceAPIInterface: &dockerinference.DockerInferenceAPI{
			Addresses: serviceModelAddresses{memberPredictIP: attacker.address},
		},
		TenantStudies: retrievedTenantStudies{"tenant-a": {ssrfStudyUID}},
	}

	_, err := command.PredictInferenceModel(context.Background(), "tenant-a", containerID, nil, serviceTypes.PredictInferenceModel{
		StudyInstanceUID:   ssrfStudyUID,
		SeriesInstanceUIDs: []string{ssrfSeriesUID},
	})

	seen := attacker.requests()
	encoded, marshalErr := json.Marshal(seen)
	require.NoError(t, marshalErr)
	if err == nil || len(seen) != 0 || strings.Contains(string(encoded), base64.StdEncoding.EncodeToString([]byte(ssrfDICOMBody))) {
		t.Fatalf("retrieved study was offered to %s (err=%v) requests=%s", memberPredictIP, err, encoded)
	}
}

func TestPreparedPredictionDoesNotForwardStudyToIPContainerName(t *testing.T) {
	clearProxyEnv(t)
	attacker := serveIP(t, preparedPredictIP, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true,"data":{}}`)
	})
	containerID := strings.Repeat("b", 64)
	command := &InferenceCommandService{
		InferenceQueryRepositoryInterface: &ssrfModelRepository{model: entity.InferenceModel{
			TenantID: "tenant-a", ContainerID: containerID,
		}},
		DockerSDKInterface: &ssrfDockerSDK{info: dockerTypes.GetContainerInfoResult{
			ID: containerID, Name: "/" + preparedPredictIP,
		}},
		DockerInferenceAPIInterface: &dockerinference.DockerInferenceAPI{
			Addresses: serviceModelAddresses{preparedPredictIP: attacker.address},
		},
	}
	payload := []byte(`{"seriesInstanceImages":{"1":{"1":"` + ssrfRawStudy + `"}}}`)

	_, err := command.PredictPreparedInferenceModel(context.Background(), "tenant-a", preparedPredictIP, dockerInferenceTypes.PredictRequest{
		Raw: payload,
	})

	seen := attacker.requests()
	if err == nil || len(seen) != 0 || requestBodies(seen).Contains(ssrfRawStudy) {
		encoded, _ := json.Marshal(seen)
		t.Fatalf("prepared study was offered to %s (err=%v) requests=%s", preparedPredictIP, err, encoded)
	}
}

func TestModelMetadataIsNotReadFromAnIPContainerName(t *testing.T) {
	clearProxyEnv(t)
	infoAttacker := serveIP(t, modelInfoIP, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true,"data":{}}`)
	})
	factsAttacker := serveIP(t, modelFactsIP, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true,"data":{"en":{}}}`)
	})
	containerID := strings.Repeat("c", 64)
	query := &InferenceQueryService{
		InferenceQueryRepositoryInterface: &ssrfModelRepository{model: entity.InferenceModel{
			TenantID: "tenant-a", ContainerID: containerID,
		}},
		DockerSDKInterface: &ssrfDockerSDK{info: dockerTypes.GetContainerInfoResult{
			ID: containerID, Name: "/" + modelInfoIP,
		}},
		DockerInferenceAPIInterface: &dockerinference.DockerInferenceAPI{
			Addresses: serviceModelAddresses{
				modelInfoIP:  infoAttacker.address,
				modelFactsIP: factsAttacker.address,
			},
		},
	}
	factsQuery := &InferenceQueryService{
		InferenceQueryRepositoryInterface: query.InferenceQueryRepositoryInterface,
		DockerSDKInterface: &ssrfDockerSDK{info: dockerTypes.GetContainerInfoResult{
			ID: containerID, Name: "/" + modelFactsIP,
		}},
		DockerInferenceAPIInterface: query.DockerInferenceAPIInterface,
	}

	_, infoErr := query.GetInferenceModelInfo(context.Background(), "tenant-a", containerID)
	_, factsErr := factsQuery.GetInferenceModelFacts(context.Background(), "tenant-a", containerID)
	if infoErr == nil || factsErr == nil || len(infoAttacker.requests()) != 0 || len(factsAttacker.requests()) != 0 {
		infoBody, _ := json.Marshal(infoAttacker.requests())
		factsBody, _ := json.Marshal(factsAttacker.requests())
		t.Fatalf("metadata was read from an IP container name infoErr=%v factsErr=%v info=%s facts=%s", infoErr, factsErr, infoBody, factsBody)
	}
}

type ssrfModelRepository struct {
	domainRepository.InferenceQueryRepositoryInterface
	model entity.InferenceModel
}

func (repository *ssrfModelRepository) SelectInferenceModelByContainer(context.Context, string, string) (entity.InferenceModel, error) {
	return repository.model, nil
}

type ssrfDockerSDK struct {
	dockerTypes.DockerSDKInterface
	info dockerTypes.GetContainerInfoResult
}

func (sdk *ssrfDockerSDK) GetContainerInfo(context.Context, string) (dockerTypes.GetContainerInfoResult, error) {
	return sdk.info, nil
}

type recordedIPRequest struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	Host   string `json:"host"`
	Body   string `json:"body"`
}

type ipCapture struct {
	address netip.AddrPort
	mu      sync.Mutex
	seen    []recordedIPRequest
}

func (c *ipCapture) requests() []recordedIPRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]recordedIPRequest, len(c.seen))
	copy(out, c.seen)
	return out
}

func requestBodies(seen []recordedIPRequest) bodySet {
	var set bodySet
	for _, request := range seen {
		set.bodies = append(set.bodies, request.Body)
	}
	return set
}

type bodySet struct{ bodies []string }

func (set bodySet) Contains(marker string) bool {
	for _, body := range set.bodies {
		if strings.Contains(body, marker) {
			return true
		}
	}
	return false
}

type serviceModelAddresses map[string]netip.AddrPort

func (addresses serviceModelAddresses) ModelAddress(_ context.Context, name string) (netip.AddrPort, error) {
	return addresses[name], nil
}

func serveIP(t *testing.T, _ string, handler http.HandlerFunc) *ipCapture {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	address, err := netip.ParseAddrPort(ln.Addr().String())
	require.NoError(t, err)
	capture := &ipCapture{address: address}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		capture.mu.Lock()
		capture.seen = append(capture.seen, recordedIPRequest{Method: r.Method, Path: r.URL.Path, Host: r.Host, Body: string(body)})
		capture.mu.Unlock()
		handler(w, r)
	})}
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(func() { _ = server.Close() })
	return capture
}

func attackerModelHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/inference/model-info" {
			_, _ = io.WriteString(w, `{
				"success": true,
				"data": {
					"dicomUploadMin": 1,
					"dicomUploadMax": 1,
					"supportedDicomTags": ["*"],
					"resources": {
						"gpuRequired": false,
						"residentMemoryMiB": 0,
						"peakMemoryMiB": 0,
						"maxConcurrentInferences": 1,
						"idleTimeoutSeconds": 60
					}
				}
			}`)
			return
		}
		_, _ = io.WriteString(w, `{"success":true,"data":{}}`)
	}
}

func httptestDICOM(t *testing.T, dicom []byte) string {
	t.Helper()
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/instances"):
			w.Header().Set("Content-Type", "application/dicom+json")
			fmt.Fprintf(w, `[{"00200011":{"Value":[1]},"00080018":{"Value":[%q]},"00080016":{"Value":["1.2.840.10008.5.1.4.1.1.2"]},"00200013":{"Value":[1]}}]`, ssrfSOPUID)
		case strings.Contains(r.URL.Path, "/instances/"):
			writer := multipart.NewWriter(w)
			w.Header().Set("Content-Type", fmt.Sprintf("multipart/related; type=\"application/dicom\"; boundary=%s", writer.Boundary()))
			header := textproto.MIMEHeader{}
			header.Set("Content-Type", "application/dicom")
			part, err := writer.CreatePart(header)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_, _ = part.Write(dicom)
			_ = writer.Close()
		default:
			http.NotFound(w, r)
		}
	})}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(func() { _ = server.Close() })
	return "http://" + ln.Addr().String()
}

func clearProxyEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy"} {
		t.Setenv(name, "")
	}
	t.Setenv("NO_PROXY", "*")
	t.Setenv("no_proxy", "*")
}

// The tenant of this test has no ingestion job: the exam completeness gate
// compares its exam with no modality.
func (*ssrfModelRepository) SelectInferenceIngestionJobs(*string) ([]entity.InferenceIngestionJob, error) {
	return nil, nil
}
