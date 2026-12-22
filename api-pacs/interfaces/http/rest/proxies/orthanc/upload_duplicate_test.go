package orthanc

import (
	"bytes"
	"context"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"api-pacs/module/orthanc/domain/entity"
)

// abandon closes the only open upload of the study under its request, which
// the lease prevents unless the request outlives it.
func (workspace *lifecycleWorkspace) abandon(t *testing.T, study string) {
	t.Helper()
	open, err := workspace.uploads.SelectOpenUploads(context.Background(), []string{study})
	require.NoError(t, err)
	require.Len(t, open, 1)
	_, err = workspace.uploads.TransitionUpload(context.Background(), entity.AbandonUpload(open[0].ID, uploadTestNow.Add(entity.UploadReceivingLease)))
	require.NoError(t, err)
}

func (workspace *lifecycleWorkspace) reads(t *testing.T, user workspaceUser, instance cachedInstance) bool {
	t.Helper()
	got := workspace.do(t, user, http.MethodGet, "/proxy/orthanc/dicom-web/studies/"+instance.studyUID+"/metadata", nil, "")
	return got.Code == http.StatusOK && strings.Contains(got.Body.String(), instance.sopUID)
}

// The late request of an ended upload sends an instance that another user's
// request has just stored and not recorded yet: it is not the late one's to
// delete.
func TestADuplicateInALateRequestIsNotDeleted(t *testing.T) {
	workspace := newLifecycleWorkspace(t)
	instance := tenantInstance("901", "PATIENT-DUPLICATE")
	recorded := make(chan int, 1)
	release := make(chan struct{})
	workspace.store.beforeStore = func() {
		workspace.abandon(t, instance.studyUID)
		stored := make(chan struct{})
		workspace.store.afterStore = func() { close(stored); <-release }
		go func() { recorded <- workspace.upload(t, colleagueA, instance, true).Code }()
		<-stored
	}
	require.Equal(t, http.StatusConflict, workspace.upload(t, uploaderA, instance, true).Code)
	close(release)
	require.Equal(t, http.StatusOK, <-recorded)
	require.True(t, workspace.store.containsSOP(instance.sopUID), "the colleague's image was deleted")
	require.True(t, workspace.reads(t, colleagueA, instance))
	workspace.retain(t, uploadTestNow.Add(entity.UploadReceivingLease))
	require.True(t, workspace.store.containsSOP(instance.sopUID))
	require.False(t, workspace.reads(t, uploaderA, instance))
}

// The other way around: the late request stored its image first. Orthanc keeps
// it and drops the colleague's, who must not be shown the first user's.
func TestADuplicateOfAnotherUsersInstanceIsNotShown(t *testing.T) {
	workspace := newLifecycleWorkspace(t)
	instance := tenantInstance("902", "PATIENT-DUPLICATE")
	accepted, stored, answered := make(chan struct{}), make(chan struct{}), make(chan int, 1)
	workspace.store.beforeStore = func() {
		workspace.abandon(t, instance.studyUID)
		workspace.store.beforeStore = func() { close(accepted); <-stored }
		go func() { answered <- workspace.upload(t, colleagueA, instance, true).Code }()
		<-accepted // the colleague's upload began while the study was not in Orthanc
		workspace.store.afterStore = func() {
			close(stored)
			assert.Equal(t, http.StatusConflict, <-answered, "the colleague's copy was not stored")
			assert.False(t, workspace.reads(t, colleagueA, instance), "the first user's image")
		}
	}
	require.Equal(t, http.StatusConflict, workspace.upload(t, uploaderA, instance, true).Code)
	assert.False(t, workspace.reads(t, colleagueA, instance), "the first user's image")
	require.False(t, workspace.store.containsSOP(instance.sopUID))

	require.Equal(t, http.StatusOK, workspace.upload(t, colleagueA, instance, true).Code, "sent again")
	require.True(t, workspace.reads(t, colleagueA, instance))
}

// Sending an instance again is no error for its uploader, recorded or, after a
// request that got no answer, not.
func TestAnUploaderSendsAnInstanceAgain(t *testing.T) {
	workspace := newLifecycleWorkspace(t)
	instance := tenantInstance("903", "PATIENT-AGAIN")
	workspace.store.afterStore = func() { panic(http.ErrAbortHandler) }
	require.Equal(t, http.StatusBadGateway, workspace.upload(t, uploaderA, instance, true).Code)
	require.True(t, workspace.store.containsSOP(instance.sopUID))
	for range 2 {
		require.Equal(t, http.StatusOK, workspace.upload(t, uploaderA, instance, true).Code)
		require.Equal(t, 1, workspace.lifetimes(t, instance.studyUID)[0].InstanceCount)
	}
}

func (workspace *lifecycleWorkspace) stow(user workspaceUser, study, accept, contentType string, body []byte) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/proxy/orthanc/dicom-web/studies/"+study, bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+user.token())
	request.Header.Set("Content-Type", contentType)
	if accept != "" {
		request.Header.Set("Accept", accept)
	}
	recorder := httptest.NewRecorder()
	workspace.router.ServeHTTP(recorder, request)
	return recorder
}

// The client chooses the format of the answer, JSON unless it asks for XML.
func TestTheAnswerToAnUploadIsInTheFormatAskedFor(t *testing.T) {
	workspace := newLifecycleWorkspace(t)
	instance := tenantInstance("904", "PATIENT-XML")
	contentType, body := part10STOWBody(instance)
	for accept, want := range map[string]string{
		"": "application/dicom+json", "*/*": "application/dicom+json", "application/json": "application/dicom+json",
		"application/dicom+json": "application/dicom+json", "application/dicom+xml": "application/dicom+xml",
	} {
		got := workspace.stow(uploaderA, instance.studyUID, accept, contentType, body)
		require.Equal(t, http.StatusOK, got.Code, got.Body.String())
		require.Equal(t, want, got.Header().Get("Content-Type"), accept)
		if want == "application/dicom+json" {
			require.JSONEq(t, `{"00080005":{"vr":"CS","Value":["ISO_IR 100"]},
				"00081190":{"vr":"UR","Value":["http://example.com/proxy/orthanc/dicom-web/studies/`+instance.studyUID+`"]},
				"00081198":{"vr":"SQ"},
				"00081199":{"vr":"SQ","Value":[{"00081150":{"vr":"UI","Value":["1.2.840.10008.5.1.4.1.1.7"]},"00081155":{"vr":"UI","Value":["`+instance.sopUID+`"]},
					"00081190":{"vr":"UR","Value":["http://example.com/proxy/orthanc/dicom-web/studies/`+instance.studyUID+`/series/`+instance.seriesUID+`/instances/`+instance.sopUID+`"]}}]}}`, got.Body.String())
			continue
		}
		var model struct {
			XMLName    xml.Name `xml:"http://dicom.nema.org/PS3.19/models/NativeDICOM NativeDicomModel"`
			Attributes []struct {
				Tag   string   `xml:"tag,attr"`
				Items []string `xml:"Item>DicomAttribute>Value"`
			} `xml:"DicomAttribute"`
		}
		require.NoError(t, xml.Unmarshal(got.Body.Bytes(), &model), got.Body.String())
		require.Equal(t, "00081199", model.Attributes[3].Tag)
		require.Equal(t, instance.sopUID, model.Attributes[3].Items[1])
	}
}

// A request Orthanc could not have stored anything of does not leave the
// upload waiting for an answer.
func TestARefusedRequestLeavesTheUploadSettled(t *testing.T) {
	workspace := newLifecycleWorkspace(t)
	instance := tenantInstance("905", "PATIENT-SETTLED")
	require.Equal(t, http.StatusOK, workspace.upload(t, uploaderA, instance, true).Code)
	contentType, stray := part10STOWBody(tenantInstance("906", "PATIENT-STRAY"))
	for name, tc := range map[string]struct {
		contentType string
		body        []byte
		want        int
	}{
		"not multipart":    {"application/dicom", stray, http.StatusUnsupportedMediaType},
		"of another study": {contentType, stray, http.StatusConflict},
		"not DICOM":        {`multipart/related; type="application/dicom"; boundary=x`, []byte("--x\r\nContent-Type: application/dicom\r\n\r\njunk\r\n--x--\r\n"), http.StatusBadRequest},
		"cut short":        {contentType, stray[:len(stray)-60], http.StatusBadRequest},
	} {
		require.Equal(t, tc.want, workspace.stow(uploaderA, instance.studyUID, "", tc.contentType, tc.body).Code, name)
		row := workspace.lifetimes(t, instance.studyUID)[0]
		require.Equal(t, entity.UploadLive, row.Status, name)
		require.Equal(t, 1, row.InstanceCount, name)
	}
	require.Len(t, workspace.store.match(nil, "", "", ""), 1)
}
