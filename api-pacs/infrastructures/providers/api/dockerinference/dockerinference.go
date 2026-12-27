package dockerinference

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"time"

	types "api-pacs/infrastructures/providers/api/dockerinference/types"
	apiError "api-pacs/internal/errors"
)

// ModelControlTokens resolves the lifecycle credential of a model container by
// the name it answers to on the model network.
type ModelControlTokens interface {
	ModelControlToken(ctx context.Context, containerName string) (string, error)
}

type DockerInferenceAPI struct {
	ControlTokens ModelControlTokens
	Addresses     ModelAddresses
}

var metadataClient = newMetadataClient()
var predictionClient = &http.Client{
	Timeout: 5 * time.Minute,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// GetModelInfo gets the model info from the docker inference API
func (d *DockerInferenceAPI) GetModelInfo(ctx context.Context, containerName string) (types.GetModelInfoResponse, error) {
	body, err := d.ReadModelMetadata(ctx, containerName, "model-info")
	if err != nil {
		// The container is named: a burst of these lines could not be traced to a model without it.
		log.Printf("Error: model info of container %q: %v", containerName, err)
		return types.GetModelInfoResponse{}, errors.New(apiError.DockerInferenceError)
	}

	var response types.GetModelInfoResponse
	err = json.Unmarshal(body, &response)
	if err != nil {
		log.Printf("Error: %v", err)
		return types.GetModelInfoResponse{}, errors.New(apiError.DockerInferenceError)
	}
	if err = response.Data.Resources.Validate(); err != nil {
		log.Printf("Invalid model resource metadata: %v", err)
		return types.GetModelInfoResponse{}, errors.New(apiError.DockerInferenceError)
	}
	if response.Data.Provenance != nil {
		if err = response.Data.Provenance.Validate(); err != nil {
			log.Printf("Invalid model provenance metadata: %v", err)
			return types.GetModelInfoResponse{}, errors.New(apiError.DockerInferenceError)
		}
	}

	return response, nil
}

// GetModelFacts gets the model facts from the docker inference API
func (d *DockerInferenceAPI) GetModelFacts(ctx context.Context, containerName string) (types.GetModelFactsResponse, error) {
	url, err := d.modelURL(ctx, containerName, "/api/inference/model-facts")
	if err != nil {
		log.Printf("Error: %v", err)
		return types.GetModelFactsResponse{}, errors.New(apiError.DockerInferenceError)
	}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		log.Printf("Error: %v", err)
		return types.GetModelFactsResponse{}, errors.New(apiError.DockerInferenceError)
	}

	// set headers
	req.Header.Set("Content-Type", "application/json")

	// request with context
	resp, err := metadataClient.Do(req.WithContext(ctx))
	if err != nil {
		log.Printf("Error: %v", err)
		return types.GetModelFactsResponse{}, errors.New(apiError.DockerInferenceError)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			log.Printf("Error: %v", err)
			return types.GetModelFactsResponse{}, errors.New(apiError.DockerInferenceError)
		}
		errorMessage := string(response)
		log.Printf("Response: %v", errorMessage)

		return types.GetModelFactsResponse{}, errors.New(apiError.DockerInferenceError)
	}

	var response types.GetModelFactsResponse
	err = json.NewDecoder(resp.Body).Decode(&response)
	if err != nil {
		log.Printf("Error: %v", err)
		return types.GetModelFactsResponse{}, errors.New(apiError.DockerInferenceError)
	}

	return response, nil
}

// Predict predicts the result from the docker inference API
func (d *DockerInferenceAPI) Predict(ctx context.Context, containerName string, request types.PredictRequest) (types.PredictResponse, error) {
	var body io.Reader
	if request.Stream != nil {
		if request.StreamLength <= 0 {
			return types.PredictResponse{}, errors.New(apiError.DockerInferenceError)
		}
		body = request.Stream
	} else if len(request.Raw) > 0 {
		body = bytes.NewReader(request.Raw)
	} else {
		buf := new(bytes.Buffer)
		if err := json.NewEncoder(buf).Encode(request); err != nil {
			log.Println("Error:", err)
			return types.PredictResponse{}, errors.New(apiError.DockerInferenceError)
		}
		body = buf
	}

	url, err := d.modelURL(ctx, containerName, "/api/inference/predict")
	if err != nil {
		log.Println("Error:", err)
		return types.PredictResponse{}, errors.New(apiError.DockerInferenceError)
	}
	req, err := http.NewRequest(http.MethodPost, url, body)
	if err != nil {
		log.Println("Error:", err)
		return types.PredictResponse{}, errors.New(apiError.DockerInferenceError)
	}

	if request.Stream != nil {
		// A plain Content-Length request, as with a buffered body: the model's
		// proxy never sees chunked encoding. The stream cannot be read twice,
		// so the transport must not replay it on a reused connection.
		req.ContentLength = request.StreamLength
		req.GetBody = nil
	}

	// set headers
	req.Header.Set("Content-Type", "application/json")

	resp, err := predictionClient.Do(req.WithContext(ctx))
	if err != nil {
		log.Println("Error:", err)
		return types.PredictResponse{}, errors.New(apiError.DockerInferenceError)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			log.Printf("Error: %v", err)
			return types.PredictResponse{}, errors.New(apiError.DockerInferenceError)
		}
		errorMessage := string(response)
		log.Printf("Response: %v", errorMessage)

		return types.PredictResponse{}, errors.New(apiError.DockerInferenceError)
	}

	var response types.PredictResponse
	err = json.NewDecoder(resp.Body).Decode(&response)
	if err != nil {
		log.Println("Error:", err)
		return types.PredictResponse{}, errors.New(apiError.DockerInferenceError)
	}

	return response, nil
}
