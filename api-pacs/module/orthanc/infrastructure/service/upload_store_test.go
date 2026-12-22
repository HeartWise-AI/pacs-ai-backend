package service

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"api-pacs/module/orthanc/domain/entity"
)

// dicomFile is a Part 10 file with padding bytes of pixel data.
func dicomFile(study, sop string, padding int) []byte {
	var file bytes.Buffer
	file.Write(make([]byte, 128))
	file.WriteString("DICM")
	element := func(group, number uint16, vr, value string) {
		if len(value)%2 == 1 {
			value += "\x00"
		}
		_ = binary.Write(&file, binary.LittleEndian, []uint16{group, number})
		file.WriteString(vr)
		if vr == "OB" {
			_ = binary.Write(&file, binary.LittleEndian, uint16(0))
			_ = binary.Write(&file, binary.LittleEndian, uint32(len(value)))
		} else {
			_ = binary.Write(&file, binary.LittleEndian, uint16(len(value)))
		}
		file.WriteString(value)
	}
	element(0x0002, 0x0010, "UI", "1.2.840.10008.1.2.1")
	element(0x0008, 0x0016, "UI", "1.2.3")
	element(0x0008, 0x0018, "UI", sop)
	element(0x0020, 0x000D, "UI", study)
	element(0x0020, 0x000E, "UI", study+".1")
	if padding > 0 {
		element(0x7FE0, 0x0010, "OB", string(make([]byte, padding)))
	}
	return file.Bytes()
}

func stowParts(files ...[]byte) *multipart.Reader {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, file := range files {
		part, _ := writer.CreatePart(map[string][]string{"Content-Type": {"application/dicom"}})
		_, _ = part.Write(file)
	}
	_ = writer.Close()
	return multipart.NewReader(&body, writer.Boundary())
}

func newStoreStage(t *testing.T) *lateStage {
	stage := newLateStage(t, 0, 240*time.Hour)
	stage.now = stage.now.Add(-entity.UploadReceivingLease)
	return stage
}

func TestStoreTellsWhatTheRequestAdded(t *testing.T) {
	stage := newStoreStage(t)
	ctx := context.Background()
	stage.orthanc.store(lateStudy, "pushed", 1, true)
	polyglot := dicomFile(lateStudy, "zip", 0)
	copy(polyglot, "PK\x03\x04")
	var result UploadResult
	err := stage.requests.Store(ctx, stage.stale, stowParts(
		dicomFile(lateStudy, "1.1", 0), dicomFile(lateStudy, "1.1", 0), dicomFile("9.9", "9.9.1", 0),
		dicomFile(lateStudy, "pushed-1", 0), polyglot, []byte("junk"), dicomFile(lateStudy, "1.2", uploadPartInMemory)), &result)
	require.NoError(t, err)
	require.True(t, result.Certain)
	require.True(t, result.Unreadable)
	require.Equal(t, []string{"1.1", "1.2"}, result.Stored)
	failures := map[string]int{}
	for _, instance := range result.Instances {
		failures[instance.SOPInstanceUID] = instance.Failure
	}
	require.Equal(t, map[string]int{"1.1": 0, "9.9.1": StoreFailedProcessing, "pushed-1": StoreFailedDuplicate, "1.2": 0}, failures)
	require.Equal(t, []string{"pushed-1", "1.1", "1.2"}, stage.orthanc.ids())
}

// Orthanc files an instance under another study than its header read here: it
// is taken out again.
func TestAnInstanceOrthancReadsDifferentlyIsDeleted(t *testing.T) {
	stage := newStoreStage(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"MainDicomTags":{"StudyInstanceUID":"hospital"}}`))
			return
		}
		stage.orthanc.ServeHTTP(w, r)
	}))
	defer server.Close()
	stage.requests.OrthancBaseURL = server.URL
	var result UploadResult
	require.NoError(t, stage.requests.Store(context.Background(), stage.stale, stowParts(dicomFile(lateStudy, "1.1", 0)), &result))
	require.Empty(t, result.Stored)
	require.Equal(t, StoreFailedProcessing, result.Instances[0].Failure)
	require.Empty(t, stage.orthanc.ids())
}

// What was stored before a request breaks off is known, and nothing is sent
// past the request's limit.
func TestARequestThatBreaksOff(t *testing.T) {
	stage := newStoreStage(t)
	ctx := context.Background()
	first := stowParts(dicomFile(lateStudy, "1.1", 0))
	part, err := first.NextRawPart()
	require.NoError(t, err)
	content, err := io.ReadAll(part)
	require.NoError(t, err)
	cut := "--x\r\nContent-Type: application/dicom\r\n\r\n" + string(content) + "\r\n--x\r\nContent-Type: application/dicom\r\n\r\n" + string(content[:200])
	var result UploadResult
	require.ErrorIs(t, stage.requests.Store(ctx, stage.stale, multipart.NewReader(bytes.NewReader([]byte(cut)), "x"), &result), ErrUploadBody)
	require.True(t, result.Certain)
	require.Equal(t, []string{"1.1"}, result.Stored)

	expired, cancel := context.WithCancel(ctx)
	cancel()
	result = UploadResult{}
	require.ErrorIs(t, stage.requests.Store(expired, stage.stale, stowParts(dicomFile(lateStudy, "1.2", 0)), &result), context.Canceled)
	require.True(t, result.Certain)
	require.Equal(t, []string{"1.1"}, stage.orthanc.ids())
}

// An instance an earlier upload of the same user refused is about to be
// deleted: it is not taken for the new upload's.
func TestARefusedInstanceIsNotTakenBack(t *testing.T) {
	stage := newStoreStage(t)
	ctx := context.Background()
	stage.orthanc.store(lateStudy, "late", 1, false)
	stage.uploads.Add(entity.StudyUpload{ID: "u0", TenantID: "tenant-a", StudyInstanceUID: lateStudy, UploadedByUserID: "uploader",
		Status: entity.UploadClosed, ClosedReason: entity.UploadClosedDeleted, DeletedAt: &stage.now})
	require.NoError(t, stage.uploads.RefuseInstances(ctx, "u0", []string{"late-1"}))
	var result UploadResult
	require.NoError(t, stage.requests.Store(ctx, stage.stale, stowParts(dicomFile(lateStudy, "late-1", 0)), &result))
	require.Equal(t, StoreFailedDuplicate, result.Instances[0].Failure)

	// not deleted while the upload receives, then deleted
	stage.retain(t)
	require.Len(t, stage.orthanc.ids(), 1)
	_, err := stage.requests.End(ctx, stage.stale, result.Stored, result.Certain)
	require.NoError(t, err)
	stage.retain(t)
	require.Empty(t, stage.orthanc.ids())
	accepted, err := stage.uploads.TransitionUpload(ctx, entity.AcceptUploadRequest("u1", stage.now))
	require.NoError(t, err)
	result = UploadResult{}
	require.NoError(t, stage.requests.Store(ctx, accepted, stowParts(dicomFile(lateStudy, "late-1", 0)), &result))
	require.Equal(t, []string{"late-1"}, result.Stored)
}
