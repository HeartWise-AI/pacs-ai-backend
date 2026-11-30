package elasticsearch_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	esdb "api-pacs/infrastructures/database/elasticsearch"
	estypes "api-pacs/infrastructures/database/elasticsearch/types"
	esentity "api-pacs/module/elasticsearch/domain/entity"
	esrepository "api-pacs/module/elasticsearch/infrastructure/repository"
	esservice "api-pacs/module/elasticsearch/infrastructure/service"
	esrest "api-pacs/module/elasticsearch/interfaces/http/rest"
)

// Bounds the audit-log search must enforce. A query_string over every field,
// a wildcard wrapped around the caller text, or a 5000-hit page is the bug.
const (
	maxAuditLogQueryLength = 128
	maxAuditLogPageSize    = 100
)

func TestAuditLogSearchRejectsEmptyQuery(t *testing.T) {
	spy, logs := auditLogSearchStack(t)

	recorder := httptest.NewRecorder()
	logs.ServeHTTP(recorder, logsRequest((&esentity.Login{}).GetModelName(), "2026-11-27", "", false))

	require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
	require.Empty(t, spy.searches(), "an empty query must be refused before a search is sent")
}

func TestAuditLogSearchRejectsOversizedQuery(t *testing.T) {
	spy, logs := auditLogSearchStack(t)
	query := strings.Repeat("a", maxAuditLogQueryLength+1)

	recorder := httptest.NewRecorder()
	logs.ServeHTTP(recorder, logsRequest((&esentity.Login{}).GetModelName(), "2026-11-27", query, false))

	require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
	require.Empty(t, spy.searches(), "an oversized query must be refused before a search is sent")
}

func TestAuditLogSearchDoesNotSendLuceneQueryString(t *testing.T) {
	queries := []string{
		`alpha OR /[a-z]+/`,
		`*aa OR *bb OR *cc OR *dd`,
	}
	for _, index := range auditIndices() {
		for _, query := range queries {
			t.Run(index+"/"+query, func(t *testing.T) {
				spy, logs := auditLogSearchStack(t)
				recorder := httptest.NewRecorder()
				logs.ServeHTTP(recorder, logsRequest(index, "2026-11-27", query, false))
				assertRejectedOrBounded(t, recorder, spy.searches(), index, query)
			})
		}
	}

	t.Run("logins/export", func(t *testing.T) {
		query := `alpha OR /[a-z]+/`
		spy, logs := auditLogSearchStack(t)
		recorder := httptest.NewRecorder()
		logs.ServeHTTP(recorder, logsRequest((&esentity.Login{}).GetModelName(), "2026-11-27", query, true))
		assertRejectedOrBounded(t, recorder, spy.searches(), (&esentity.Login{}).GetModelName(), query)
	})
}

func TestAuditLogSearchLiteralQueryStaysBounded(t *testing.T) {
	for _, index := range auditIndices() {
		t.Run(index, func(t *testing.T) {
			spy, logs := auditLogSearchStack(t)
			recorder := httptest.NewRecorder()
			logs.ServeHTTP(recorder, logsRequest(index, "2026-11-27", "example", false))

			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			searches := spy.searches()
			require.Len(t, searches, 1)
			assertBoundedAuditSearch(t, searches[0], index, "example")
		})
	}
}

func TestAuditLogSearchWithoutPermissionDoesNotSearch(t *testing.T) {
	spy, logs := auditLogSearchStack(t)
	// Rebuild the route without logs.view against the same cluster spy.
	logs = logsRouter(logsController(t, spy), callerTenant, false)

	recorder := httptest.NewRecorder()
	logs.ServeHTTP(recorder, logsRequest((&esentity.Login{}).GetModelName(), "2026-11-27", `alpha OR /[a-z]+/`, false))

	require.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
	require.Empty(t, spy.searches())
}

func assertRejectedOrBounded(t *testing.T, recorder *httptest.ResponseRecorder, searches []capturedSearch, index, query string) {
	t.Helper()
	if len(searches) == 0 {
		require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
		return
	}
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Len(t, searches, 1)
	assertBoundedAuditSearch(t, searches[0], index, query)
}

func assertBoundedAuditSearch(t *testing.T, search capturedSearch, index, query string) {
	t.Helper()
	require.Equal(t, "/"+index+"/_search", search.path)
	require.NotContains(t, search.body, "*"+query+"*")
	require.Contains(t, search.body, callerTenant)

	var payload any
	require.NoError(t, json.Unmarshal([]byte(search.body), &payload))
	require.False(t, jsonHasKey(payload, "query_string"), "search body must not use query_string: %s", search.body)
	if size, ok := jsonNumber(payload, "size"); ok {
		require.LessOrEqual(t, size, maxAuditLogPageSize, "page size %d exceeds %d", size, maxAuditLogPageSize)
	}
	require.False(t, jsonHasAllFieldsPattern(payload), "search must not expand over every field: %s", search.body)
	assertTextQueryFieldsAreFixed(t, payload)
}

func assertTextQueryFieldsAreFixed(t *testing.T, payload any) {
	t.Helper()
	var walk func(any)
	walk = func(node any) {
		switch value := node.(type) {
		case map[string]any:
			for _, key := range []string{"simple_query_string", "query_string", "multi_match"} {
				clause, ok := value[key]
				if !ok {
					continue
				}
				object, ok := clause.(map[string]any)
				require.True(t, ok)
				fields, ok := object["fields"].([]any)
				require.True(t, ok && len(fields) > 0, "%s needs an explicit field list", key)
				for _, field := range fields {
					text, _ := field.(string)
					require.NotContains(t, text, "*")
				}
				if defaultField, ok := object["default_field"].(string); ok {
					require.NotContains(t, defaultField, "*")
				}
			}
			for _, child := range value {
				walk(child)
			}
		case []any:
			for _, child := range value {
				walk(child)
			}
		}
	}
	walk(payload)
}

func jsonHasKey(node any, key string) bool {
	switch value := node.(type) {
	case map[string]any:
		if _, ok := value[key]; ok {
			return true
		}
		for _, child := range value {
			if jsonHasKey(child, key) {
				return true
			}
		}
	case []any:
		for _, child := range value {
			if jsonHasKey(child, key) {
				return true
			}
		}
	}
	return false
}

func jsonHasAllFieldsPattern(node any) bool {
	switch value := node.(type) {
	case map[string]any:
		if fields, ok := value["fields"].([]any); ok {
			for _, field := range fields {
				if field == "*" {
					return true
				}
			}
		}
		if value["default_field"] == "*" {
			return true
		}
		for _, child := range value {
			if jsonHasAllFieldsPattern(child) {
				return true
			}
		}
	case []any:
		for _, child := range value {
			if jsonHasAllFieldsPattern(child) {
				return true
			}
		}
	}
	return false
}

func jsonNumber(node any, key string) (int, bool) {
	object, ok := node.(map[string]any)
	if !ok {
		return 0, false
	}
	number, ok := object[key].(float64)
	if !ok {
		return 0, false
	}
	return int(number), true
}

func auditLogSearchStack(t *testing.T) (*searchSpy, http.Handler) {
	t.Helper()
	spy := &searchSpy{}
	server := httptest.NewServer(spy)
	t.Cleanup(server.Close)
	spy.server = server
	return spy, logsRouter(logsController(t, spy), callerTenant, true)
}

func logsController(t *testing.T, spy *searchSpy) *esrest.ElasticsearchQueryController {
	t.Helper()
	handler, err := esdb.NewTypedClient(estypes.Config{ElasticsearchURL: spy.server.URL})
	require.NoError(t, err)
	repository := &esrepository.ElasticsearchQueryRepository{ElasticsearchDBHandlerInterface: handler}
	service := &esservice.ElasticsearchQueryService{
		ElasticsearchQueryRepositoryInterface: &esrepository.ElasticsearchQueryRepositoryCircuitBreaker{
			ElasticsearchQueryRepositoryInterface: repository,
		},
	}
	return &esrest.ElasticsearchQueryController{ElasticsearchQueryServiceInterface: service}
}

type capturedSearch struct {
	path string
	body string
}

type searchSpy struct {
	server *httptest.Server
	mu     sync.Mutex
	hits   []capturedSearch
}

func (spy *searchSpy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/_search") {
		spy.mu.Lock()
		spy.hits = append(spy.hits, capturedSearch{path: r.URL.Path, body: string(body)})
		spy.mu.Unlock()
	}
	w.Header().Set("X-Elastic-Product", "Elasticsearch")
	w.Header().Set("Content-Type", "application/json")
	if strings.HasSuffix(r.URL.Path, "/_search") {
		_, _ = w.Write([]byte(`{"took":1,"timed_out":false,"_shards":{"total":1,"successful":1,"skipped":0,"failed":0},"hits":{"hits":[]}}`))
		return
	}
	_, _ = w.Write([]byte(`{"version":{"number":"8.7.1"}}`))
}

func (spy *searchSpy) searches() []capturedSearch {
	spy.mu.Lock()
	defer spy.mu.Unlock()
	out := make([]capturedSearch, len(spy.hits))
	copy(out, spy.hits)
	return out
}
