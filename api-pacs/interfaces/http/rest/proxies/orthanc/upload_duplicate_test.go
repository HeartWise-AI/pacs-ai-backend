package orthanc

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"api-pacs/module/orthanc/domain/entity"
)

// While a user's request is storing, or may still be, nobody else begins an
// upload of the study: an instance that lands is that user's, though Orthanc
// answers a duplicate like a new instance.
func TestNobodyElseUploadsAStudyBeingStored(t *testing.T) {
	workspace := newLifecycleWorkspace(t)
	instance := tenantInstance("901", "PATIENT-DUPLICATE")
	for _, answered := range []bool{false, true} {
		workspace.store.beforeStore = func() {
			workspace.retain(t, uploadTestNow.Add(entity.UploadRequestLimit))
			require.Equal(t, http.StatusConflict, workspace.upload(t, colleagueA, instance, true).Code)
			if !answered {
				panic(http.ErrAbortHandler)
			}
		}
		code := workspace.upload(t, uploaderA, instance, true).Code
		require.Equal(t, map[bool]int{false: http.StatusBadGateway, true: http.StatusOK}[answered], code)
		require.Equal(t, http.StatusConflict, workspace.upload(t, colleagueA, instance, true).Code)
	}
	require.Len(t, workspace.store.match(nil, instance.studyUID, "", ""), 1)
	workspace.requireNotTheTenants(t, instance)
}

// Sending an instance again is no error for its uploader. One Orthanc stored
// without saying so is recorded at once.
func TestAnUploaderSendsAnInstanceAgain(t *testing.T) {
	workspace := newLifecycleWorkspace(t)
	instance := tenantInstance("903", "PATIENT-AGAIN")
	workspace.store.afterStore = func() {}
	require.Equal(t, http.StatusInternalServerError, workspace.upload(t, uploaderA, instance, true).Code)
	require.Equal(t, 1, workspace.lifetimes(t, instance.studyUID)[0].InstanceCount)
	for range 2 {
		require.Equal(t, http.StatusOK, workspace.upload(t, uploaderA, instance, true).Code)
		require.Equal(t, 1, workspace.lifetimes(t, instance.studyUID)[0].InstanceCount)
	}
}

// The client gets Orthanc's answer as it is, and Orthanc the client's request.
func TestOrthancsAnswerIsPassedOn(t *testing.T) {
	const answer = `<NativeDicomModel><!-- as Orthanc wrote it --><DicomAttribute tag="00081199" vr="SQ"/></NativeDicomModel>`
	workspace := newLifecycleWorkspace(t)
	instance := tenantInstance("904", "PATIENT-XML")
	contentType, body := part10STOWBody(instance)
	for _, status := range []int{http.StatusOK, http.StatusBadRequest, http.StatusConflict, http.StatusUnsupportedMediaType} {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/dicom-web/studies/"+instance.studyUID {
				workspace.store.ServeHTTP(w, r)
				return
			}
			received, _ := io.ReadAll(r.Body)
			if !bytes.Equal(body, received) || r.Header.Get("Accept") != "application/dicom+xml" || r.Header.Get("Content-Type") != contentType {
				status = http.StatusTeapot
			}
			w.Header().Set("Content-Type", "application/dicom+xml")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(answer))
		}))
		t.Setenv("ORTHANC_BASE_URL", upstream.URL)
		request := httptest.NewRequest(http.MethodPost, "/proxy/orthanc/dicom-web/studies", bytes.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+uploaderA.token())
		request.Header.Set("Content-Type", contentType)
		request.Header.Set("Accept", "application/dicom+xml")
		got := httptest.NewRecorder()
		workspace.router.ServeHTTP(got, request)
		upstream.Close()
		require.Equal(t, status, got.Code)
		require.Equal(t, answer, got.Body.String())
		require.Equal(t, "application/dicom+xml", got.Header().Get("Content-Type"))
		require.Equal(t, entity.UploadClaimed, workspace.lifetimes(t, instance.studyUID)[0].Status, "it is settled: nothing was stored")
	}
}

// A client that sends its images too slowly, or hangs up, is cut off, and
// Orthanc with it: the request never outlives the upload.
func TestARequestIsCutOff(t *testing.T) {
	for name, hangsUp := range map[string]bool{"past the limit": false, "by the client": true} {
		t.Run(name, func(t *testing.T) {
			defer func(limit time.Duration) { uploadRequestLimit = limit }(uploadRequestLimit)
			uploadRequestLimit = time.Minute
			if !hangsUp {
				uploadRequestLimit = 300 * time.Millisecond
			}
			workspace := newLifecycleWorkspace(t)
			instance := tenantInstance("905", "PATIENT-SLOW")
			reached, cut := make(chan struct{}), make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/dicom-web/studies/"+instance.studyUID {
					close(reached)
					_, _ = io.Copy(io.Discard, r.Body)
					close(cut)
					return
				}
				workspace.store.ServeHTTP(w, r)
			}))
			defer upstream.Close()
			t.Setenv("ORTHANC_BASE_URL", upstream.URL)
			ended := make(chan struct{})
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(ended)
				workspace.router.ServeHTTP(w, r)
			}))
			defer gateway.Close()

			contentType, body := part10STOWBody(instance)
			reader, writer := io.Pipe()
			defer writer.Close()
			go func() { _, _ = writer.Write(body[:len(body)-20]) }() // and never the rest
			ctx, hangUp := context.WithCancel(context.Background())
			defer hangUp()
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, gateway.URL+"/proxy/orthanc/dicom-web/studies", reader)
			require.NoError(t, err)
			request.Header.Set("Authorization", "Bearer "+uploaderA.token())
			request.Header.Set("Content-Type", contentType)
			go func() {
				if response, err := http.DefaultTransport.RoundTrip(request); err == nil {
					response.Body.Close()
				}
			}()
			<-reached
			if hangsUp {
				hangUp()
			}
			for _, done := range []chan struct{}{cut, ended} {
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("the request goes on")
				}
			}
			upload := workspace.lifetimes(t, instance.studyUID)[0]
			require.Equal(t, entity.UploadReceiving, upload.Status, "Orthanc may still be storing")
			require.Zero(t, upload.OpenRequests)
		})
	}
}
