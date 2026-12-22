package service

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStoredUIDs(t *testing.T) {
	const (
		stored  = `"00081199":{"vr":"SQ","Value":[{"00081150":{"vr":"UI","Value":["1.2.840"]},"00081155":{"vr":"UI","Value":["1.1"]},"00081190":{"vr":"UR","Value":["http://host/studies/1.5"]}},{"00081155":{"vr":"UI","Value":["1.2"]}}]}`
		failed  = `"00081198":{"vr":"SQ","Value":[{"00081155":{"vr":"UI","Value":["1.9"]},"00081197":{"vr":"US","Value":[272]}}]}`
		xmlHead = `<?xml version="1.0" encoding="utf-8"?><NativeDicomModel xmlns="http://dicom.nema.org/PS3.19/models/NativeDICOM"><DicomAttribute tag="00080005" vr="CS"><Value number="1">ISO_IR 100</Value></DicomAttribute>`
		xmlSOP  = `<Item number="1"><DicomAttribute tag="00081150" vr="UI"><Value number="1">1.2.840</Value></DicomAttribute><DicomAttribute tag="00081155" vr="UI"><Value number="1">1.1</Value></DicomAttribute></Item>`
	)
	for name, tc := range map[string]struct {
		status int
		answer string
		uids   []string
		told   bool
	}{
		"stored":                   {http.StatusOK, `{` + stored + `,"00081198":{"vr":"SQ"}}`, []string{"1.1", "1.2"}, true},
		"stored, others refused":   {http.StatusConflict, `{` + failed + `,` + stored + `}`, []string{"1.1", "1.2"}, true},
		"stored, others not DICOM": {http.StatusBadRequest, `{` + stored + `}`, []string{"1.1", "1.2"}, true},
		"refused":                  {http.StatusConflict, `{` + failed + `,"00081199":{"vr":"SQ"}}`, nil, true},
		"refused, no list":         {http.StatusConflict, `{` + failed + `}`, nil, true},
		"nothing sent":             {http.StatusOK, `{"00081198":{"vr":"SQ"},"00081199":{"vr":"SQ"}}`, nil, true},
		"not multipart":            {http.StatusUnsupportedMediaType, `1.2.3 is not supported`, nil, true},
		"an unnamed one":           {http.StatusOK, `{"00081199":{"Value":[{}]}}`, nil, false},
		"no list":                  {http.StatusOK, `{` + failed + `}`, nil, false},
		"not an answer":            {http.StatusOK, `<html>1.2.3</html>`, nil, false},
		"empty":                    {http.StatusOK, ``, nil, false},
		"timed out":                {http.StatusRequestTimeout, `{` + stored + `}`, nil, false},
		"broken":                   {http.StatusInternalServerError, `{` + stored + `}`, nil, false},
		"XML":                      {http.StatusOK, xmlHead + `<DicomAttribute tag="00081198" vr="SQ"/><DicomAttribute tag="00081199" vr="SQ">` + xmlSOP + `</DicomAttribute></NativeDicomModel>`, []string{"1.1"}, true},
		"XML, refused":             {http.StatusConflict, xmlHead + `<DicomAttribute tag="00081198" vr="SQ">` + xmlSOP + `</DicomAttribute><DicomAttribute tag="00081199" vr="SQ"/></NativeDicomModel>`, nil, true},
		"XML, no list":             {http.StatusOK, xmlHead + `</NativeDicomModel>`, nil, false},
		"XML cut short":            {http.StatusOK, xmlHead, nil, false},
	} {
		uids, told := storedUIDs(tc.status, []byte(tc.answer))
		require.Equal(t, tc.told, told, name)
		require.Equal(t, tc.uids, uids, name)
	}
}
