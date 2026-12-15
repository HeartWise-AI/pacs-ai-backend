package elasticsearch

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/elastic/go-elasticsearch/v8"
	"github.com/elastic/go-elasticsearch/v8/typedapi/cat/indices"
	"github.com/elastic/go-elasticsearch/v8/typedapi/core/index"
	"github.com/elastic/go-elasticsearch/v8/typedapi/core/search"
	ecsTypes "github.com/elastic/go-elasticsearch/v8/typedapi/types"
	"github.com/elastic/go-elasticsearch/v8/typedapi/types/enums/sortorder"

	"api-pacs/infrastructures/database/elasticsearch/types"
	"api-pacs/internal/logredact"
)

// ElasticsearchDBHandler elasticsearch db handler
type ElasticsearchDBHandler struct {
	TypedClient *elasticsearch.TypedClient
}

// GetAllIndices get all indices from elasticsearch
func (c *ElasticsearchDBHandler) GetAllIndices() (indices.Response, error) {
	res, err := c.TypedClient.Cat.Indices().Do(context.Background())
	if err != nil {
		return nil, err
	}

	return res, nil
}

// NewTypedClient create a new typed client for elasticsearch api
func NewTypedClient(config types.Config) (*ElasticsearchDBHandler, error) {
	typedclient, err := elasticsearch.NewTypedClient(elasticsearch.Config{
		Addresses: []string{config.ElasticsearchURL},
		Username:  config.Username,
		Password:  config.Password,
	})
	if err != nil {
		return nil, err
	}

	return &ElasticsearchDBHandler{
		TypedClient: typedclient,
	}, nil
}

// IndexDocument index a document
func (c *ElasticsearchDBHandler) IndexDocument(ctx context.Context, index string, document interface{}) (*index.Response, error) {
	res, err := c.TypedClient.Index(index).Request(document).Do(ctx)
	if err != nil {
		return nil, err
	}

	return res, nil
}

// CreateDocument creates a document with a fixed ID (op_type create, which
// data streams require). An existing document with that ID is not changed and
// reports created=false without error, so resending an event is harmless.
func (c *ElasticsearchDBHandler) CreateDocument(ctx context.Context, index, id string, body []byte) (bool, error) {
	_, err := c.TypedClient.Create(index, id).Raw(bytes.NewReader(body)).Do(ctx)
	if err == nil {
		return true, nil
	}
	var esErr *ecsTypes.ElasticsearchError
	if errors.As(err, &esErr) && esErr.Status == http.StatusConflict {
		return false, nil
	}
	return false, err
}

// SearchRaw runs a search request body on an index and returns each hit's
// stored document.
func (c *ElasticsearchDBHandler) SearchRaw(ctx context.Context, index string, body []byte) ([][]byte, error) {
	res, err := c.TypedClient.Search().Index(index).Raw(bytes.NewReader(body)).Do(ctx)
	if err != nil {
		var esErr *ecsTypes.ElasticsearchError
		if errors.As(err, &esErr) && esErr.Status == http.StatusNotFound {
			return nil, nil
		}
		return nil, err
	}
	documents := make([][]byte, 0, len(res.Hits.Hits))
	for _, hit := range res.Hits.Hits {
		documents = append(documents, hit.Source_)
	}
	return documents, nil
}

// auditLogSearchFields are the audit log text fields the search text is matched against.
var auditLogSearchFields = []string{
	"tenant_id",
	"tenant_name",
	"session_id",
	"user_id",
	"email",
	"name",
	"role",
	"specialty",
	"license_no",
	"action",
	"actor_user_id",
	"actor_role",
	"outcome",
	"modality_id",
	"query_id",
	"container_id",
	"container_name",
	"inference_model_id",
	"inference_model_name",
	"docker_image",
	"model",
	"model_name",
	"model_version",
	"patient_id",
	"study_instance_uid",
	"series_instance_uid",
	"series_instance_uids",
	"custom_series_instance_uid",
	"custom_sop_instance_uid",
}

// pseudonymFields maps each pseudonymised audit field to its pseudonym kind.
var pseudonymFields = map[string]string{
	"email":                      logredact.KindEmail,
	"name":                       logredact.KindName,
	"license_no":                 logredact.KindLicense,
	"patient_id":                 logredact.KindPatient,
	"study_instance_uid":         logredact.KindStudy,
	"study_hash":                 logredact.KindStudy,
	"series_instance_uid":        logredact.KindSeries,
	"series_instance_uids":       logredact.KindSeries,
	"custom_series_instance_uid": logredact.KindSeries,
	"custom_sop_instance_uid":    logredact.KindInstance,
}

func pseudonymQueries(tenantID, text string) []ecsTypes.Query {
	text = strings.TrimSpace(text)
	if text == "" || tenantID == "" {
		return nil
	}
	fields := make([]string, 0, len(pseudonymFields))
	for field := range pseudonymFields {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	queries := make([]ecsTypes.Query, 0, len(fields))
	for _, field := range fields {
		queries = append(queries, ecsTypes.Query{
			Term: map[string]ecsTypes.TermQuery{
				field + ".keyword": {Value: logredact.Pseudonym(tenantID, pseudonymFields[field], text)},
			},
		})
	}
	return queries
}

// SearchDocuments search ecs documents
func (c *ElasticsearchDBHandler) SearchDocuments(ctx context.Context, param types.SearchDocument) (*search.Response, error) {
	size := 100
	lenient := true
	startDateTimestamp := ecsTypes.Float64(param.StartDate)
	endtDateTimestamp := ecsTypes.Float64(param.EndDate)

	var mustQuery []ecsTypes.Query

	// check if query is not empty
	if len(param.Query) > 0 {
		should := []ecsTypes.Query{{
			// match analyzes the text as plain terms, so Lucene wildcard and
			// regular expression syntax in the caller's text is never evaluated.
			MultiMatch: &ecsTypes.MultiMatchQuery{
				Query:   param.Query,
				Fields:  auditLogSearchFields,
				Lenient: &lenient,
			},
		}}
		// Identifiers are stored as tenant pseudonyms: an admin who types an
		// email, a name or a UID still finds its entries.
		should = append(should, pseudonymQueries(param.TenantID, param.Query)...)
		mustQuery = append(mustQuery, ecsTypes.Query{
			Bool: &ecsTypes.BoolQuery{Should: should, MinimumShouldMatch: 1},
		})
	}

	res, err := c.TypedClient.Search().Index(param.Index).Request(&search.Request{
		Query: &ecsTypes.Query{
			Bool: &ecsTypes.BoolQuery{
				Must: mustQuery,
				Filter: []ecsTypes.Query{
					{
						// tenant_id is dynamically mapped as analyzed text, so only the
						// keyword subfield matches the whole tenant ID exactly.
						Term: map[string]ecsTypes.TermQuery{
							"tenant_id.keyword": {Value: param.TenantID},
						},
					},
					{
						Range: map[string]ecsTypes.RangeQuery{
							"timestamp": ecsTypes.NumberRangeQuery{
								Gte: &startDateTimestamp,
								Lte: &endtDateTimestamp,
							},
						},
					},
				},
			},
		},
		Size: &size,
		Sort: []ecsTypes.SortCombinations{
			ecsTypes.SortOptions{
				SortOptions: map[string]ecsTypes.FieldSort{
					"timestamp": {
						Order: &sortorder.SortOrder{
							Name: "desc", // TODO: should be from params
						},
					},
				},
			},
		},
	}).Do(ctx)
	if err != nil {
		return nil, err
	}

	return res, nil
}
