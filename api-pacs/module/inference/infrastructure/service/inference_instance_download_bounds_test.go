package service

import (
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	"api-pacs/infrastructures/providers/api/orthanc"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	accessEntity "api-pacs/module/access/domain/entity"
	iamEntity "api-pacs/module/iam/domain/entity"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/domain/repository"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// Ceilings a prediction must enforce while it turns a selected series into
// an in-memory predict payload. One series inside the model's series bounds
// is enough to pass every check that exists today.
const (
	requiredMaxInstancesPerSeries        = 8
	requiredMaxInstanceBytes             = 64 << 10
	requiredMaxSeriesBytes               = 128 << 10
	requiredMaxParallelInstanceDownloads = 2
	downloadReadSlack                    = 32 << 10
)

const (
	downloadStudyUID  = "1.2.3"
	downloadSeriesUID = "1.2.3.4"
)

type downloadBoundsModelAPI struct {
	dockerInferenceTypes.DockerInferenceAPIInterface
	tags    []string
	minimum int
	maximum int
}

func (api *downloadBoundsModelAPI) GetModelInfo(context.Context, string) (dockerInferenceTypes.GetModelInfoResponse, error) {
	response := dockerInferenceTypes.GetModelInfoResponse{}
	response.Data.DicomUploadMin = api.minimum
	response.Data.DicomUploadMax = api.maximum
	response.Data.SupportedDicomTags = api.tags
	return response, nil
}

type downloadBoundsRepository struct {
	repository.InferenceQueryRepositoryInterface
}

func (repository *downloadBoundsRepository) SelectInferenceModelByContainer(context.Context, string, string) (entity.InferenceModel, error) {
	return entity.InferenceModel{OutputMode: entity.OutputModeJSON}, nil
}

type downloadBoundsDockerSDK struct {
	dockerTypes.DockerSDKInterface
}

func (sdk *downloadBoundsDockerSDK) GetContainerInfo(context.Context, string) (dockerTypes.GetContainerInfoResult, error) {
	return dockerTypes.GetContainerInfoResult{Name: "/model-container"}, nil
}

// predictDownloadStore speaks the DICOMweb responses OrthancAPI actually parses:
// a QIDO instance list, a multipart WADO instance, instance metadata, and the
// bulk-data part ConvertBulkDataURIToInlineBinary reads.
type predictDownloadStore struct {
	server *httptest.Server

	mu            sync.Mutex
	wadoCalls     int
	metadataCalls int
	inFlight      int
	peakInFlight  int

	dicomBytes atomic.Int64
	bulkBytes  atomic.Int64

	block       bool
	release     chan struct{}
	releaseOnce sync.Once

	instances    int
	instanceSize int
	bulkSize     int
}

func newPredictDownloadStore(instances, instanceSize, bulkSize int, block bool) *predictDownloadStore {
	store := &predictDownloadStore{
		release:      make(chan struct{}),
		block:        block,
		instances:    instances,
		instanceSize: instanceSize,
		bulkSize:     bulkSize,
	}
	store.server = httptest.NewServer(store)
	return store
}

func (store *predictDownloadStore) Close() {
	store.unblock()
	store.server.Close()
}

func (store *predictDownloadStore) unblock() {
	store.releaseOnce.Do(func() { close(store.release) })
}

func (store *predictDownloadStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/bulk/pixel":
		writeOctetStream(w, store.bulkSize, &store.bulkBytes)
	case strings.HasSuffix(r.URL.Path, "/metadata"):
		store.mu.Lock()
		store.metadataCalls++
		store.mu.Unlock()
		store.writeMetadata(w)
	case strings.Count(r.URL.Path, "/instances/") == 1:
		store.trackDownload(w, r)
	default:
		store.writeInstanceList(w)
	}
}

func (store *predictDownloadStore) trackDownload(w http.ResponseWriter, r *http.Request) {
	store.mu.Lock()
	store.wadoCalls++
	store.inFlight++
	if store.inFlight > store.peakInFlight {
		store.peakInFlight = store.inFlight
	}
	store.mu.Unlock()

	if store.block {
		<-store.release
	}

	writeDICOMPart(w, store.instanceSize, &store.dicomBytes)

	store.mu.Lock()
	store.inFlight--
	store.mu.Unlock()
}

func (store *predictDownloadStore) writeInstanceList(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/dicom+json")
	var builder strings.Builder
	builder.WriteByte('[')
	for index := 1; index <= store.instances; index++ {
		if index > 1 {
			builder.WriteByte(',')
		}
		sop := fmt.Sprintf("%s.%d", downloadSeriesUID, index)
		fmt.Fprintf(&builder, `{"00200011":{"Value":[1]},"00080018":{"Value":[%q]},"00080016":{"Value":["1.2.840.10008.5.1.4.1.1.2"]},"00200013":{"Value":[%d]}}`, sop, index)
	}
	builder.WriteByte(']')
	_, _ = io.WriteString(w, builder.String())
}

func (store *predictDownloadStore) writeMetadata(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/dicom+json")
	fmt.Fprintf(w, `[{"7FE00010":{"vr":"OW","BulkDataURI":"%s/bulk/pixel"}}]`, store.server.URL)
}

func (store *predictDownloadStore) calls() (wado, metadata, peak int) {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.wadoCalls, store.metadataCalls, store.peakInFlight
}

func writeDICOMPart(w http.ResponseWriter, size int, read *atomic.Int64) {
	writer := multipart.NewWriter(w)
	w.Header().Set("Content-Type", fmt.Sprintf("multipart/related; type=\"application/dicom\"; boundary=%s", writer.Boundary()))
	header := textproto.MIMEHeader{}
	header.Set("Content-Type", "application/dicom")
	header.Set("Content-Length", strconv.Itoa(size))
	part, err := writer.CreatePart(header)
	if err != nil {
		return
	}
	_, _ = io.Copy(part, &countingReader{remaining: size, read: read})
	_ = writer.Close()
}

func writeOctetStream(w http.ResponseWriter, size int, read *atomic.Int64) {
	writer := multipart.NewWriter(w)
	w.Header().Set("Content-Type", fmt.Sprintf("multipart/related; type=\"application/octet-stream\"; boundary=%s", writer.Boundary()))
	header := textproto.MIMEHeader{}
	header.Set("Content-Type", "application/octet-stream")
	header.Set("Content-Length", strconv.Itoa(size))
	part, err := writer.CreatePart(header)
	if err != nil {
		return
	}
	_, _ = io.Copy(part, &countingReader{remaining: size, read: read})
	_ = writer.Close()
}

type countingReader struct {
	remaining int
	read      *atomic.Int64
}

func (reader *countingReader) Read(buffer []byte) (int, error) {
	if reader.remaining == 0 {
		return 0, io.EOF
	}
	if len(buffer) > reader.remaining {
		buffer = buffer[:reader.remaining]
	}
	for index := range buffer {
		buffer[index] = 'D'
	}
	reader.remaining -= len(buffer)
	reader.read.Add(int64(len(buffer)))
	// Keep the synthetic producer from filling the kernel socket buffer before
	// the client can inspect the multipart Content-Length and close the body.
	// The assertion measures application reads, not transport write-ahead.
	time.Sleep(time.Millisecond)
	return len(buffer), nil
}

func predictService(store *predictDownloadStore, tags []string, minimum, maximum int) *InferenceCommandService {
	return &InferenceCommandService{
		InferenceQueryRepositoryInterface: &downloadBoundsRepository{},
		DockerSDKInterface:                &downloadBoundsDockerSDK{},
		DockerInferenceAPIInterface: &downloadBoundsModelAPI{
			tags: tags, minimum: minimum, maximum: maximum,
		},
		OrthancAPIInterface:            orthanc.Init(store.server.URL),
		OrthancCommandServiceInterface: completeExamGate(),
		TenantStudies:                  retrievedTenantStudies{"tenant-a": {downloadStudyUID}},
	}
}

func predictOneSeries(service *InferenceCommandService) (dockerInferenceTypes.PredictRequest, error) {
	request, _, err := service.GenerateInferenceModelPredictRequest(
		context.Background(),
		"tenant-a",
		"container-a",
		serviceTypes.PredictInferenceModel{
			StudyInstanceUID:   downloadStudyUID,
			SeriesInstanceUIDs: []string{downloadSeriesUID},
		},
	)
	return request, err
}

func TestOrdinaryWorkspaceUserHoldsModelUse(t *testing.T) {
	access := accessEntity.ForRole(iamEntity.UserRole, nil)
	require.True(t, access.Has(accessEntity.PermModelsUse))
}

func TestPredictImageDownloadRejectsOversizedSeriesBeforeAnyFetch(t *testing.T) {
	store := newPredictDownloadStore(requiredMaxInstancesPerSeries+1, 16, 0, false)
	defer store.Close()

	_, err := predictOneSeries(predictService(store, []string{"*"}, 1, 1))

	wado, _, _ := store.calls()
	require.Zero(t, wado, "instance files were downloaded after the series was already over the instance cap")
	require.Error(t, err)
}

func TestPredictImageDownloadStopsReadingAnOversizedInstance(t *testing.T) {
	store := newPredictDownloadStore(1, 1<<20, 0, false)
	defer store.Close()

	request, err := predictOneSeries(predictService(store, []string{"*"}, 1, 1))

	require.LessOrEqual(t, store.dicomBytes.Load(), int64(requiredMaxInstanceBytes+downloadReadSlack))
	require.Error(t, err)
	require.Empty(t, request.SeriesInstanceImages)
}

func TestPredictImageDownloadRejectsWhenSeriesBytesExceedCap(t *testing.T) {
	const instanceSize = 48 << 10
	store := newPredictDownloadStore(4, instanceSize, 0, false)
	defer store.Close()

	request, err := predictOneSeries(predictService(store, []string{"*"}, 1, 1))

	require.Greater(t, 4*instanceSize, requiredMaxSeriesBytes)
	require.Less(t, instanceSize, requiredMaxInstanceBytes)
	require.LessOrEqual(t, store.dicomBytes.Load(), int64(requiredMaxSeriesBytes+downloadReadSlack))
	require.Error(t, err)
	require.Empty(t, request.SeriesInstanceImages)
}

func TestPredictImageDownloadBoundsParallelFetches(t *testing.T) {
	store := newPredictDownloadStore(requiredMaxInstancesPerSeries, 8, 0, true)
	defer store.Close()

	finished := make(chan struct{})
	var request dockerInferenceTypes.PredictRequest
	var err error
	go func() {
		request, err = predictOneSeries(predictService(store, []string{"*"}, 1, 1))
		close(finished)
	}()

	var started, peak int
	require.Eventually(t, func() bool {
		wado, _, seen := store.calls()
		if wado == started && wado > 0 {
			peak = seen
			return true
		}
		started = wado
		return false
	}, 2*time.Second, 20*time.Millisecond)
	store.unblock()

	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("prediction did not return after instance downloads were released")
	}

	require.NoError(t, err)
	require.NotEmpty(t, request.SeriesInstanceImages)
	require.LessOrEqual(t, peak, requiredMaxParallelInstanceDownloads)
}

func TestPredictImageDownloadAcceptsSeriesInsideCaps(t *testing.T) {
	const payload = 32
	store := newPredictDownloadStore(1, payload, 0, false)
	defer store.Close()

	request, err := predictOneSeries(predictService(store, []string{"*"}, 1, 1))

	require.NoError(t, err)
	require.Len(t, request.SeriesInstanceImages, 1)
	stored := request.SeriesInstanceImages[1][1]
	require.NotEmpty(t, stored)
	require.LessOrEqual(t, store.dicomBytes.Load(), int64(requiredMaxInstanceBytes))
}

func TestPredictMetadataDownloadRejectsOversizedSeriesBeforeAnyFetch(t *testing.T) {
	store := newPredictDownloadStore(requiredMaxInstancesPerSeries+1, 0, 16, false)
	defer store.Close()

	_, err := predictOneSeries(predictService(store, []string{"00080018"}, 1, 1))

	_, metadata, _ := store.calls()
	require.Zero(t, metadata, "instance metadata was fetched after the series was already over the instance cap")
	require.Zero(t, store.bulkBytes.Load())
	require.Error(t, err)
}

func TestPredictMetadataDownloadStopsReadingOversizedBulkData(t *testing.T) {
	store := newPredictDownloadStore(1, 0, 1<<20, false)
	defer store.Close()

	request, err := predictOneSeries(predictService(store, []string{"00080018"}, 1, 1))

	require.LessOrEqual(t, store.bulkBytes.Load(), int64(requiredMaxInstanceBytes+downloadReadSlack))
	require.Error(t, err)
	require.Empty(t, request.SeriesInstanceMetadata)
}

// The tenant of this test has no ingestion job: the exam completeness gate
// compares its exam with no modality.
func (*downloadBoundsRepository) SelectInferenceIngestionJobs(*string) ([]entity.InferenceIngestionJob, error) {
	return nil, nil
}
