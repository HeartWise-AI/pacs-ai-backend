package interfaces_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"api-pacs/interfaces"
	"api-pacs/interfaces/http/rest"
)

func TestInitRouterMountsSingleModelTree(t *testing.T) {
	// Regression for the chi duplicate Mount("/model") panic that broke
	// openapi_docs_auth_test and the Unit tests job when admin routes were
	// extracted into a helper that opened a second /model subrouter.
	interfaces.UseEmptyServiceContainerForTests()
	t.Setenv("STUDY_SERVICE_BASE_URL", "")
	t.Setenv("STUDY_SERVICE_INGEST_TOKEN", "")
	require.NotPanics(t, func() {
		handler := rest.ChiRouter().InitRouter()
		require.NotNil(t, handler)
	})
}
