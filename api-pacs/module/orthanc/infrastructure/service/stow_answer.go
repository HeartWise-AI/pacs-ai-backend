package service

import (
	"encoding/json"
	"encoding/xml"
	"net/http"
)

// Attributes of a STOW-RS answer (PS3.18 10.5.3).
const (
	referencedSOPSequence    = "00081199" // the instances stored
	referencedSOPInstanceUID = "00081155"
)

// storedUIDs returns the SOP Instance UIDs Orthanc's STOW-RS answer lists as
// stored, and false when it does not tell. A refusal (400, 409) lists those of
// the request that were stored all the same; one without a list stored nothing.
func storedUIDs(status int, answer []byte) ([]string, bool) {
	refused := status == http.StatusBadRequest || status == http.StatusConflict || status == http.StatusUnsupportedMediaType
	if !refused && status != http.StatusOK && status != http.StatusAccepted {
		return nil, false
	}
	uids, ok := storedInJSON(answer)
	if !ok {
		uids, ok = storedInXML(answer)
	}
	return uids, ok || refused
}

func storedInJSON(answer []byte) ([]string, bool) {
	var attributes map[string]struct {
		Value []json.RawMessage `json:"Value"`
	}
	if json.Unmarshal(answer, &attributes) != nil {
		return nil, false
	}
	stored, listed := attributes[referencedSOPSequence]
	if !listed {
		return nil, false
	}
	var uids []string
	for _, item := range stored.Value {
		var instance map[string]struct {
			Value []string `json:"Value"`
		}
		// The attributes of an item are UIDs and URLs.
		if json.Unmarshal(item, &instance) != nil || len(instance[referencedSOPInstanceUID].Value) != 1 {
			return nil, false
		}
		uids = append(uids, instance[referencedSOPInstanceUID].Value[0])
	}
	return uids, true
}

func storedInXML(answer []byte) ([]string, bool) {
	var model struct {
		XMLName    xml.Name `xml:"NativeDicomModel"`
		Attributes []struct {
			Tag   string `xml:"tag,attr"`
			Items []struct {
				Attributes []struct {
					Tag    string   `xml:"tag,attr"`
					Values []string `xml:"Value"`
				} `xml:"DicomAttribute"`
			} `xml:"Item"`
		} `xml:"DicomAttribute"`
	}
	if xml.Unmarshal(answer, &model) != nil {
		return nil, false
	}
	var uids []string
	listed := false
	for _, sequence := range model.Attributes {
		if sequence.Tag != referencedSOPSequence {
			continue
		}
		listed = true
		for _, item := range sequence.Items {
			named := false
			for _, attribute := range item.Attributes {
				if attribute.Tag == referencedSOPInstanceUID && len(attribute.Values) == 1 {
					uids, named = append(uids, attribute.Values[0]), true
				}
			}
			if !named {
				return nil, false
			}
		}
	}
	return uids, listed
}
