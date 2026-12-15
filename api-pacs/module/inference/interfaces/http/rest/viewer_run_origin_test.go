package rest

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

type fakeViewerUploads struct {
	uploads map[string]bool
	err     error
	calls   int
}

func (f *fakeViewerUploads) IsLiveTenantUpload(_ context.Context, tenantID, studyInstanceUID string) (bool, error) {
	f.calls++
	return f.uploads[tenantID+"/"+studyInstanceUID], f.err
}

func TestCheckedViewerOrigin(t *testing.T) {
	uploads := &fakeViewerUploads{uploads: map[string]bool{"tenant-a/1.2.3": true}}
	ctx := context.Background()

	require.Equal(t, "upload-autorun", checkedViewerOrigin(ctx, uploads, "tenant-a", "1.2.3", "upload-autorun"))
	require.Equal(t, "client-upload-autorun", checkedViewerOrigin(ctx, uploads, "tenant-a", "9.9.9", "upload-autorun"), "not an upload")
	require.Equal(t, "client-upload-autorun", checkedViewerOrigin(ctx, uploads, "tenant-b", "1.2.3", "upload-autorun"), "another tenant's upload")
	require.Equal(t, "client-upload-autorun", checkedViewerOrigin(ctx, nil, "tenant-a", "1.2.3", "upload-autorun"), "no checker")
	require.Equal(t, "client-upload-autorun", checkedViewerOrigin(ctx, &fakeViewerUploads{err: errors.New("db down")}, "tenant-a", "1.2.3", "upload-autorun"))

	calls := uploads.calls
	for _, origin := range []string{"", "viewer-request", "wake-run"} {
		require.Equal(t, origin, checkedViewerOrigin(ctx, uploads, "tenant-a", "9.9.9", origin))
	}
	require.Equal(t, calls, uploads.calls, "only upload-autorun is looked up")
}
