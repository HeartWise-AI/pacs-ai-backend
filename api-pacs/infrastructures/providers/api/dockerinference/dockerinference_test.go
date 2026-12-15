package dockerinference

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/providers/api/dockerinference/types"
)

const testContainerName = "model"

type staticAddresses map[string]netip.AddrPort

func (addresses staticAddresses) ModelAddress(_ context.Context, name string) (netip.AddrPort, error) {
	address, ok := addresses[name]
	if !ok {
		return netip.AddrPort{}, errors.New("no such container")
	}
	return address, nil
}

// serverAddresses resolves testContainerName to server, as Docker resolves a
// container to its model-network address.
func serverAddresses(server *httptest.Server) staticAddresses {
	return staticAddresses{testContainerName: netip.MustParseAddrPort(server.Listener.Addr().String())}
}

func TestModelRequestsGoOnlyToTheResolvedContainerAddress(t *testing.T) {
	var hosts []string
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		hosts = append(hosts, request.Host)
		_, _ = response.Write([]byte("{}"))
	}))
	t.Cleanup(server.Close)
	api := &DockerInferenceAPI{Addresses: serverAddresses(server)}

	_, err := api.Predict(context.Background(), testContainerName, types.PredictRequest{})
	require.NoError(t, err)
	require.Equal(t, []string{server.Listener.Addr().String()}, hosts)

	for _, name := range []string{"unknown", "127.0.0.1:80", "host/path", "user@host", "http://host"} {
		_, err = api.Predict(context.Background(), name, types.PredictRequest{})
		require.Error(t, err, name)
	}
	_, err = (&DockerInferenceAPI{}).Predict(context.Background(), testContainerName, types.PredictRequest{})
	require.Error(t, err, "a client without a Docker resolver must not dial the name")
	require.Len(t, hosts, 1)
}

func TestConcurrentInferenceRequestsUseRaceSafeClients(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		if request.URL.Path == "/api/inference/model-info" {
			_, _ = response.Write([]byte(`{
				"success": true,
				"data": {
					"resources": {
						"gpuRequired": true,
						"residentMemoryMiB": 100,
						"peakMemoryMiB": 200,
						"maxConcurrentInferences": 1,
						"idleTimeoutSeconds": 600
					}
				}
			}`))
			return
		}
		_, _ = response.Write([]byte("{}"))
	}))
	t.Cleanup(server.Close)

	containerName := testContainerName
	api := &DockerInferenceAPI{Addresses: serverAddresses(server)}
	requestErrors := make(chan error, 30)
	var requests sync.WaitGroup

	for index := 0; index < 10; index++ {
		requests.Add(3)
		go func() {
			defer requests.Done()
			_, err := api.GetModelInfo(context.Background(), containerName)
			requestErrors <- err
		}()
		go func() {
			defer requests.Done()
			_, err := api.GetModelFacts(context.Background(), containerName)
			requestErrors <- err
		}()
		go func() {
			defer requests.Done()
			_, err := api.Predict(context.Background(), containerName, types.PredictRequest{})
			requestErrors <- err
		}()
	}

	requests.Wait()
	close(requestErrors)
	for err := range requestErrors {
		require.NoError(t, err)
	}
}

func TestGetModelInfoDecodesAndValidatesResources(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		_, _ = response.Write([]byte(`{
			"success": true,
			"message": "ok",
			"data": {
				"modelId": "DeepCORO_CTO",
				"resources": {
					"gpuRequired": true,
					"residentMemoryMiB": 5744,
					"peakMemoryMiB": 6488,
					"maxConcurrentInferences": 1,
					"idleTimeoutSeconds": 600
				}
			}
		}`))
	}))
	t.Cleanup(server.Close)

	response, err := (&DockerInferenceAPI{Addresses: serverAddresses(server)}).GetModelInfo(context.Background(), testContainerName)
	require.NoError(t, err)
	require.Equal(t, 5744, response.Data.Resources.ResidentMemoryMiB)
	require.Equal(t, 6488, response.Data.Resources.PeakMemoryMiB)
}

func TestGetModelInfoRejectsMissingResources(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		_, _ = response.Write([]byte(`{"success":true,"data":{"modelId":"invalid"}}`))
	}))
	t.Cleanup(server.Close)

	_, err := (&DockerInferenceAPI{Addresses: serverAddresses(server)}).GetModelInfo(context.Background(), testContainerName)
	require.Error(t, err)
}

func TestGetModelInfoRejectsMalformedProvenance(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		_, _ = response.Write([]byte(`{
			"success": true,
			"data": {
				"modelId": "invalid",
				"resources": {
					"gpuRequired": true,
					"residentMemoryMiB": 5744,
					"peakMemoryMiB": 6488,
					"maxConcurrentInferences": 1,
					"idleTimeoutSeconds": 600
				},
				"provenance": {
					"sourceRepository": "HeartWise-AI/pacs-ai-backend",
					"sourceRevision": null,
					"modelRepository": "heartwise/model",
					"modelRevision": "not-an-immutable-revision",
					"weightsPath": "models/model.pt",
					"weightsSha256": "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
				}
			}
		}`))
	}))
	t.Cleanup(server.Close)

	_, err := (&DockerInferenceAPI{Addresses: serverAddresses(server)}).GetModelInfo(context.Background(), testContainerName)
	require.Error(t, err)
}
