package service

import (
	"errors"
	"log"
	"math"
	"runtime/debug"

	apiError "api-pacs/internal/errors"
)

const rtStructSOPClassUID = "1.2.840.10008.5.1.4.1.1.481.3"

// predictInstanceTags holds the QIDO tags the prediction builders key on.
// Instances are stored by tenants through STOW-RS, so none of them can be
// assumed present or well-typed.
type predictInstanceTags struct {
	seriesNumber   int
	sopInstanceUID string
	isRTStruct     bool
}

func parsePredictInstanceTags(instance map[string]interface{}) (predictInstanceTags, error) {
	seriesNumber, err := dicomJSONInt(instance, "00200011")
	if err != nil {
		return predictInstanceTags{}, err
	}
	sopInstanceUID, err := dicomJSONString(instance, "00080018")
	if err != nil {
		return predictInstanceTags{}, err
	}
	sopClassUID, err := dicomJSONString(instance, "00080016")
	if err != nil {
		return predictInstanceTags{}, err
	}
	return predictInstanceTags{
		seriesNumber:   seriesNumber,
		sopInstanceUID: sopInstanceUID,
		isRTStruct:     sopClassUID == rtStructSOPClassUID,
	}, nil
}

// predictInstanceNumber returns ok=false when the instance number element is
// absent, which callers treat as an instance to skip.
func predictInstanceNumber(instance map[string]interface{}) (int, bool, error) {
	if _, ok := instance["00200013"]; !ok {
		return 0, false, nil
	}
	instanceNumber, err := dicomJSONInt(instance, "00200013")
	if err != nil {
		return 0, false, err
	}
	return instanceNumber, true, nil
}

func dicomJSONFirstValue(instance map[string]interface{}, tag string) (interface{}, bool) {
	element, ok := instance[tag].(map[string]interface{})
	if !ok {
		return nil, false
	}
	values, ok := element["Value"].([]interface{})
	if !ok || len(values) == 0 {
		return nil, false
	}
	return values[0], true
}

func dicomJSONString(instance map[string]interface{}, tag string) (string, error) {
	value, ok := dicomJSONFirstValue(instance, tag)
	if !ok {
		return "", errors.New(apiError.DICOMParseError)
	}
	text, ok := value.(string)
	if !ok || text == "" {
		return "", errors.New(apiError.DICOMParseError)
	}
	return text, nil
}

// dicomJSONInt reads an IS element, which DICOM bounds to a signed 32-bit integer.
func dicomJSONInt(instance map[string]interface{}, tag string) (int, error) {
	value, ok := dicomJSONFirstValue(instance, tag)
	if !ok {
		return 0, errors.New(apiError.DICOMParseError)
	}
	number, ok := value.(float64)
	if !ok || number != math.Trunc(number) || number < math.MinInt32 || number > math.MaxInt32 {
		return 0, errors.New(apiError.DICOMParseError)
	}
	return int(number), nil
}

// recoverPredictWorkerPanic must be deferred directly in each errgroup worker:
// errgroup does not recover panics and the HTTP recovery middleware only
// covers the request goroutine.
func recoverPredictWorkerPanic(err *error) {
	if recovered := recover(); recovered != nil {
		log.Printf("[dicom-web] event=predict_worker_panic panic_type=%T stack=%s", recovered, debug.Stack())
		*err = errors.New(apiError.InferenceError)
	}
}
