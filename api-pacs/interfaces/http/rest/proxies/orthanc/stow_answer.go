package orthanc

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"api-pacs/interfaces/http/rest/viewmodels"
	apiError "api-pacs/internal/errors"
	orthancService "api-pacs/module/orthanc/infrastructure/service"
)

// stowStatus follows Orthanc's STOW-RS: 400 when a part is not DICOM, 409 when
// an instance was refused, 200 otherwise.
func stowStatus(result orthancService.UploadResult, err error) int {
	switch {
	case !result.Certain || errors.Is(err, orthancService.ErrOrthancUnanswered):
		return http.StatusBadGateway
	case errors.Is(err, orthancService.ErrUploadBody) || (err == nil && result.Unreadable):
		return http.StatusBadRequest
	case err != nil:
		return http.StatusInternalServerError
	}
	for _, instance := range result.Instances {
		if instance.Failure != 0 {
			return http.StatusConflict
		}
	}
	return http.StatusOK
}

func writeStoreError(w http.ResponseWriter, status int) {
	response := viewmodels.HTTPResponseVM{Status: status, Success: false, Message: "The images could not all be stored. Send them again.", ErrorCode: apiError.OrthancError}
	if status == http.StatusBadRequest {
		response.Message, response.ErrorCode = "Cannot read the DICOM instances of the request.", apiError.DICOMParseError
	}
	response.JSON(w)
}

// stowRetrieveURL is where the client of a STOW-RS request reaches the study.
func stowRetrieveURL(r *http.Request, study string) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	path := r.URL.Path
	if index := strings.Index(path, "/studies"); index >= 0 {
		path = path[:index]
	}
	return scheme + "://" + r.Host + path + "/studies/" + study
}

// dicomAttribute is one attribute of a STOW-RS answer: value, or items when
// its VR is SQ.
type dicomAttribute struct {
	tag, vr, keyword string
	value            interface{}
	items            [][]dicomAttribute
}

// writeSTOWAnswer writes the Store Instances Response Module (PS3.18 10.5.3)
// in DICOM JSON or, as Orthanc does, in XML for "Accept: application/dicom+xml".
func writeSTOWAnswer(w http.ResponseWriter, r *http.Request, status int, retrieveURL string, instances []orthancService.UploadedInstance) {
	stored := dicomAttribute{tag: "00081199", vr: "SQ", keyword: "ReferencedSOPSequence"}
	failed := dicomAttribute{tag: "00081198", vr: "SQ", keyword: "FailedSOPSequence"}
	for _, instance := range instances {
		item := []dicomAttribute{
			{tag: "00081150", vr: "UI", keyword: "ReferencedSOPClassUID", value: instance.SOPClassUID},
			{tag: "00081155", vr: "UI", keyword: "ReferencedSOPInstanceUID", value: instance.SOPInstanceUID},
		}
		if instance.Failure != 0 {
			failed.items = append(failed.items, append(item, dicomAttribute{tag: "00081197", vr: "US", keyword: "FailureReason", value: instance.Failure}))
			continue
		}
		stored.items = append(stored.items, append(item, dicomAttribute{tag: "00081190", vr: "UR", keyword: "RetrieveURL",
			value: retrieveURL + "/series/" + instance.SeriesInstanceUID + "/instances/" + instance.SOPInstanceUID}))
	}
	answer := []dicomAttribute{{tag: "00080005", vr: "CS", keyword: "SpecificCharacterSet", value: "ISO_IR 100"}}
	if len(stored.items) > 0 {
		answer = append(answer, dicomAttribute{tag: "00081190", vr: "UR", keyword: "RetrieveURL", value: retrieveURL})
	}
	answer = append(answer, failed, stored)

	var body bytes.Buffer
	if accepted, _, err := mime.ParseMediaType(r.Header.Get("Accept")); err == nil && accepted == "application/dicom+xml" {
		w.Header().Set("Content-Type", accepted)
		body.WriteString(xml.Header + `<NativeDicomModel xmlns="http://dicom.nema.org/PS3.19/models/NativeDICOM">`)
		writeDICOMXML(&body, answer)
		body.WriteString("</NativeDicomModel>\n")
	} else {
		w.Header().Set("Content-Type", "application/dicom+json")
		_ = json.NewEncoder(&body).Encode(dicomJSON(answer))
	}
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}

func dicomJSON(attributes []dicomAttribute) map[string]interface{} {
	object := map[string]interface{}{}
	for _, attribute := range attributes {
		encoded := map[string]interface{}{"vr": attribute.vr}
		var values []interface{}
		for _, item := range attribute.items {
			values = append(values, dicomJSON(item))
		}
		if attribute.value != nil {
			values = append(values, attribute.value)
		}
		if len(values) > 0 {
			encoded["Value"] = values
		}
		object[attribute.tag] = encoded
	}
	return object
}

func writeDICOMXML(body *bytes.Buffer, attributes []dicomAttribute) {
	for _, attribute := range attributes {
		fmt.Fprintf(body, `<DicomAttribute tag="%s" vr="%s" keyword="%s">`, attribute.tag, attribute.vr, attribute.keyword)
		for index, item := range attribute.items {
			body.WriteString(`<Item number="` + strconv.Itoa(index+1) + `">`)
			writeDICOMXML(body, item)
			body.WriteString("</Item>")
		}
		if attribute.value != nil {
			body.WriteString(`<Value number="1">`)
			_ = xml.EscapeText(body, []byte(fmt.Sprint(attribute.value)))
			body.WriteString("</Value>")
		}
		body.WriteString("</DicomAttribute>")
	}
}
