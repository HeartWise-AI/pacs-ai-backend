package orthanc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"api-pacs/infrastructures/providers/api/orthanc/types"
	apiError "api-pacs/internal/errors"
)

func TestAQueryWithoutAnIDIsAFailureNotAnEmptyResult(t *testing.T) {
	for reply, want := range map[string]string{`{}`: apiError.OrthancError, `{"ID":"q1"}`: apiError.MissingRecord} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				_, _ = w.Write([]byte(reply))
				return
			}
			_, _ = w.Write([]byte(`[]`))
		}))
		_, _, err := (&OrthancAPI{BaseURL: server.URL}).FindModalityStudies(context.Background(), "PACS", types.QueryModalitiesRequest{})
		server.Close()
		if err == nil || err.Error() != want {
			t.Fatalf("reply %s: %v, want %s", reply, err, want)
		}
	}
}
