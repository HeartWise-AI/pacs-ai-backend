package dockerinference

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadModelMetadataIsBoundedAndPreservesContract(t *testing.T) {
	for _, body := range []string{`{"success":true,"data":{"en":{"selector":"x"},"fr":{"description":"texte"}}}`, `{"data":{}}`} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "/api/inference/model-facts", r.URL.Path)
			fmt.Fprint(w, body)
		}))
		result, err := (&DockerInferenceAPI{}).ReadModelMetadata(context.Background(), strings.TrimPrefix(server.URL, "http://"), "model-facts")
		server.Close()
		require.NoError(t, err)
		require.JSONEq(t, body, string(result))
	}
	for _, body := range []string{`{"success":false,"data":{}}`, `{"data":null}`, `{"data":[]}`, `[]`, `invalid`, `{"data":{}} {}`, strings.Repeat("x", (4<<20)+1)} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
		_, err := (&DockerInferenceAPI{}).ReadModelMetadata(context.Background(), strings.TrimPrefix(server.URL, "http://"), "model-info")
		server.Close()
		require.Error(t, err)
	}
}

func TestReadModelMetadataRejectsRedirectsTargetsAndCancellation(t *testing.T) {
	api := &DockerInferenceAPI{}
	for _, target := range []string{"host/path", "user@host", "http://host", "host?x"} {
		_, err := api.ReadModelMetadata(context.Background(), target, "model-info")
		require.Error(t, err)
	}
	_, err := api.ReadModelMetadata(context.Background(), "host", "predict")
	require.Error(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/unexpected", 302) }))
	defer server.Close()
	name := strings.TrimPrefix(server.URL, "http://")
	_, err = api.ReadModelMetadata(context.Background(), name, "model-info")
	require.ErrorContains(t, err, "302")
	_, err = api.GetModelInfo(context.Background(), name)
	require.Error(t, err, "legacy pin validation must reject redirects too")
	success := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":{}}`) }))
	defer success.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = api.ReadModelMetadata(ctx, strings.TrimPrefix(success.URL, "http://"), "model-info")
	require.ErrorIs(t, err, context.Canceled)
}

func TestMetadataTransportDoesNotUseEnvironmentProxies(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://untrusted-proxy:8080")
	client := newMetadataClient()
	require.Nil(t, client.Transport.(*http.Transport).Proxy)
	require.ErrorIs(t, client.CheckRedirect(nil, nil), http.ErrUseLastResponse)
}
