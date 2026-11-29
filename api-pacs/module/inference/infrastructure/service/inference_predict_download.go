package service

import (
	"context"
	"errors"
	"log"
	"sync"

	"golang.org/x/sync/semaphore"

	apiError "api-pacs/internal/errors"
	"api-pacs/internal/inputlimits"
)

const (
	defaultPredictMaxInstancesPerSeries = 2048
	defaultPredictMaxInstanceBytes      = 512 << 20
	defaultPredictMaxPredictionBytes    = 2 << 30
	defaultPredictMaxParallelDownloads  = 4
	defaultPredictMaxInFlightBytes      = 4 << 30
)

// PredictDownloadLimits bound the DICOM a prediction reads from Orthanc into
// its payload.
type PredictDownloadLimits struct {
	// MaxInstancesPerSeries refuses a selected series with more instances
	// before any instance of the prediction is downloaded.
	MaxInstancesPerSeries int
	// MaxInstanceBytes stops reading one instance file, metadata document or
	// bulk-data part.
	MaxInstanceBytes int64
	// MaxPredictionBytes stops a prediction once its downloads together read
	// this much.
	MaxPredictionBytes   int64
	MaxParallelDownloads int
}

// minimalPredictDownloadLimits apply to every limit a service is built
// without; production wiring sets ConfiguredPredictDownloadLimits.
var minimalPredictDownloadLimits = PredictDownloadLimits{
	MaxInstancesPerSeries: 8,
	MaxInstanceBytes:      64 << 10,
	MaxPredictionBytes:    128 << 10,
	MaxParallelDownloads:  2,
}

// ConfiguredPredictDownloadLimits resolves the prediction download limits from
// the environment.
func ConfiguredPredictDownloadLimits() PredictDownloadLimits {
	return PredictDownloadLimits{
		MaxInstancesPerSeries: configuredInferenceInputPositiveInt("INFERENCE_MAX_INSTANCES_PER_SERIES", defaultPredictMaxInstancesPerSeries),
		MaxInstanceBytes:      int64(configuredInferenceInputPositiveInt("INFERENCE_MAX_INSTANCE_BYTES", defaultPredictMaxInstanceBytes)),
		MaxPredictionBytes:    int64(configuredInferenceInputPositiveInt("INFERENCE_MAX_PREDICT_BYTES", defaultPredictMaxPredictionBytes)),
		MaxParallelDownloads:  configuredInferenceInputPositiveInt("INFERENCE_MAX_PARALLEL_INSTANCE_DOWNLOADS", defaultPredictMaxParallelDownloads),
	}
}

func (limits PredictDownloadLimits) orMinimal() PredictDownloadLimits {
	if limits.MaxInstancesPerSeries <= 0 {
		limits.MaxInstancesPerSeries = minimalPredictDownloadLimits.MaxInstancesPerSeries
	}
	if limits.MaxInstanceBytes <= 0 {
		limits.MaxInstanceBytes = minimalPredictDownloadLimits.MaxInstanceBytes
	}
	if limits.MaxPredictionBytes <= 0 {
		limits.MaxPredictionBytes = minimalPredictDownloadLimits.MaxPredictionBytes
	}
	if limits.MaxParallelDownloads <= 0 {
		limits.MaxParallelDownloads = minimalPredictDownloadLimits.MaxParallelDownloads
	}
	return limits
}

// predictPayloadInFlight holds, for the whole process, the DICOM bytes of every
// prediction payload from download until its prediction returns. Downloads
// never wait for it, so predictions cannot deadlock on each other.
var predictPayloadInFlight = sync.OnceValue(func() *semaphore.Weighted {
	return semaphore.NewWeighted(int64(configuredInferenceInputPositiveInt("INFERENCE_MAX_PREDICT_INFLIGHT_BYTES", defaultPredictMaxInFlightBytes)))
})

type predictDownloadError struct {
	code string
}

func (err *predictDownloadError) Error() string {
	return err.code
}

func (err *predictDownloadError) Unwrap() error {
	return inputlimits.ErrReadLimitExceeded
}

var (
	errPredictInputTooLarge        = &predictDownloadError{code: apiError.InferenceInputTooLarge}
	errPredictInputCapacityReached = &predictDownloadError{code: apiError.InferenceInputCapacityExceeded}
)

// asPredictDownloadError turns a limit hit by a listing or download into the
// public error of its limit.
func asPredictDownloadError(err error) error {
	var downloadError *predictDownloadError
	if errors.As(err, &downloadError) {
		return downloadError
	}
	if errors.Is(err, inputlimits.ErrReadLimitExceeded) {
		return errPredictInputTooLarge
	}
	return err
}

func (service *InferenceCommandService) rejectPredictDownload(tenantID, containerID string, err error) error {
	err = asPredictDownloadError(err)
	var reason string
	switch {
	case errors.Is(err, errPredictInputTooLarge):
		reason = "download_limit"
	case errors.Is(err, errPredictInputCapacityReached):
		reason = "download_capacity"
	default:
		return err
	}
	ObserveInferenceInputRejection(reason)
	log.Printf("[security] event=inference_input_rejected reason=%s tenant_id=%s container_id=%s", reason, tenantID, containerID)
	return err
}

const rtStructSOPClassUID = "1.2.840.10008.5.1.4.1.1.481.3"

// predictInstance is one listed instance of a selected series.
type predictInstance struct {
	seriesInstanceUID string
	sopInstanceUID    string
	seriesNumber      int
	sopInstanceNumber int
	rtstruct          bool
	// skip marks an instance without an instance number; its series still counts.
	skip bool
}

// listPredictInstances lists every selected series before any of their
// instances is downloaded.
func (service *InferenceCommandService) listPredictInstances(ctx context.Context, studyInstanceUID string, seriesInstanceUIDs []string, maxInstances int) ([]predictInstance, error) {
	var listed []predictInstance
	for _, seriesInstanceUID := range seriesInstanceUIDs {
		instances, err := service.OrthancAPIInterface.GetDICOMWebSeriesInstances(ctx, studyInstanceUID, seriesInstanceUID, maxInstances)
		if err != nil {
			return nil, err
		}
		for _, instance := range instances {
			parsed, err := parsePredictInstance(seriesInstanceUID, instance)
			if err != nil {
				return nil, err
			}
			listed = append(listed, parsed)
		}
	}
	return listed, nil
}

func parsePredictInstance(seriesInstanceUID string, instance map[string]interface{}) (predictInstance, error) {
	seriesNumber, hasSeriesNumber := firstDICOMJSONValue[float64](instance, "00200011")
	sopInstanceUID, hasSOPInstanceUID := firstDICOMJSONValue[string](instance, "00080018")
	sopClassUID, hasSOPClassUID := firstDICOMJSONValue[string](instance, "00080016")
	if !hasSeriesNumber || !hasSOPInstanceUID || !hasSOPClassUID {
		return predictInstance{}, errors.New(apiError.DICOMParseError)
	}
	parsed := predictInstance{
		seriesInstanceUID: seriesInstanceUID,
		sopInstanceUID:    sopInstanceUID,
		seriesNumber:      int(seriesNumber),
	}

	// check for RTSTRUCT
	if sopClassUID == rtStructSOPClassUID {
		parsed.rtstruct = true
		parsed.sopInstanceNumber = parsed.seriesNumber // in RTSTRUCT, sopInstanceUID = seriesInstanceUID
		return parsed, nil
	}

	// if a study got series but no instance, skip it
	if _, ok := instance["00200013"]; !ok {
		log.Println("[dicom-web] skipping because 00200013 is missing")
		parsed.skip = true
		return parsed, nil
	}
	instanceNumber, ok := firstDICOMJSONValue[float64](instance, "00200013")
	if !ok {
		return predictInstance{}, errors.New(apiError.DICOMParseError)
	}
	parsed.sopInstanceNumber = int(instanceNumber)
	return parsed, nil
}

func firstDICOMJSONValue[T any](instance map[string]interface{}, tag string) (T, bool) {
	var value T
	element, ok := instance[tag].(map[string]interface{})
	if !ok {
		return value, false
	}
	values, ok := element["Value"].([]interface{})
	if !ok || len(values) == 0 {
		return value, false
	}
	value, ok = values[0].(T)
	return value, ok
}

// predictPayloadBudget hands the downloads of one prediction their byte
// reservations. A download reserves a whole instance limit, or what is left of
// the prediction limit when no other download runs, so concurrent downloads
// cannot together read past the prediction limit.
type predictPayloadBudget struct {
	limits   PredictDownloadLimits
	inFlight *semaphore.Weighted

	mu          sync.Mutex
	released    chan struct{}
	remaining   int64
	outstanding int
	held        int64
}

func (service *InferenceCommandService) newPredictPayloadBudget() *predictPayloadBudget {
	limits := service.PredictDownloadLimits.orMinimal()
	return &predictPayloadBudget{
		limits:    limits,
		inFlight:  predictPayloadInFlight(),
		released:  make(chan struct{}),
		remaining: limits.MaxPredictionBytes,
	}
}

func (budget *predictPayloadBudget) reserve(ctx context.Context) (*predictDownload, error) {
	for {
		budget.mu.Lock()
		if budget.remaining >= budget.limits.MaxInstanceBytes || (budget.outstanding == 0 && budget.remaining > 0) {
			size := min(budget.remaining, budget.limits.MaxInstanceBytes)
			budget.remaining -= size
			budget.outstanding++
			budget.mu.Unlock()
			return &predictDownload{budget: budget, size: size}, nil
		}
		if budget.outstanding == 0 {
			budget.mu.Unlock()
			return nil, errPredictInputTooLarge
		}
		released := budget.released
		budget.mu.Unlock()

		select {
		case <-released:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// close returns the payload's bytes to the process once the prediction is done
// with it.
func (budget *predictPayloadBudget) close() {
	budget.mu.Lock()
	defer budget.mu.Unlock()
	budget.inFlight.Release(budget.held)
	budget.held = 0
}

// predictDownload is the reservation of one download; it is used by one
// goroutine at a time.
type predictDownload struct {
	budget *predictPayloadBudget
	size   int64
	used   int64
}

func (download *predictDownload) Charge(n int64) error {
	if download.used+n > download.size {
		return errPredictInputTooLarge
	}
	if !download.budget.inFlight.TryAcquire(n) {
		return errPredictInputCapacityReached
	}
	download.used += n
	return nil
}

// finish ends the reservation. What the download read still counts against the
// prediction limit; it stays in the process budget only when kept in the
// payload.
func (download *predictDownload) finish(keep bool) {
	budget := download.budget
	budget.mu.Lock()
	defer budget.mu.Unlock()
	budget.remaining += download.size - download.used
	if keep {
		budget.held += download.used
	} else {
		budget.inFlight.Release(download.used)
	}
	budget.outstanding--
	close(budget.released)
	budget.released = make(chan struct{})
}
