package medlog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

// farFuture disables the clock-skew check when re-validating stored events.
var farFuture = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

// DocumentSource yields a tenant's stored documents in chain order; next
// returns nil at the end.
type DocumentSource interface {
	Next(ctx context.Context) ([]byte, error)
}

// VerifyReport is the result of Verify.
type VerifyReport struct {
	TenantID string `json:"tenant_id"`
	Events   int    `json:"events"`
	FirstSeq int64  `json:"first_seq"`
	LastSeq  int64  `json:"last_seq"`
	LastHash string `json:"last_hash"`
	// HeadSeq is the database chain head read after the walk; events
	// chained since then are not an error.
	HeadSeq   int64 `json:"database_head_seq"`
	Unshipped int   `json:"unshipped"`
	// SetAside counts events that wait for a person (requeue or acknowledge),
	// Acknowledged the ones a person closed: both are missing from the log,
	// only the first is a problem.
	SetAside     int `json:"set_aside"`
	Acknowledged int `json:"acknowledged"`
	// Missing counts events chained or shipped over a minute ago that come
	// after the end of the stored chain: they should be in Elasticsearch.
	Missing int `json:"missing_from_elasticsearch"`
	// Pending counts events that wait for over a minute for their place in
	// the chain: the worker is stopped or stuck.
	Pending int `json:"pending_over_a_minute"`
	// JobsWithoutStart counts processing jobs created since the tenant's log
	// began that have no inference-start, and FinishedJobsWithoutOutput the
	// finished ones that have no human-output: the job trigger (migration
	// 000020) swallows its errors as a WARNING, so they show up only here.
	JobsWithoutStart          int    `json:"jobs_without_start"`
	FinishedJobsWithoutOutput int    `json:"finished_jobs_without_output"`
	OK                        bool   `json:"ok"`
	Problem                   string `json:"problem,omitempty"`
	SchemaInvalid             int    `json:"schema_invalid"`
}

// Verify walks a tenant's whole chain from its first event, checks every
// hash and link and validates every document. It then checks that the last
// stored event is the one the database chained at that seq, that no event
// chained more than a minute ago is missing after it, and that none waits
// longer than that to be chained. Newer events are not an error; a time in the
// future is.
func Verify(ctx context.Context, db *sqlx.DB, tenantID string, source DocumentSource) (VerifyReport, error) {
	report := VerifyReport{TenantID: tenantID}
	verifier := NewVerifier(0, GenesisHash)
	for {
		raw, err := source.Next(ctx)
		if err != nil {
			return report, err
		}
		if raw == nil {
			break
		}
		if err := verifier.Add(raw); err != nil {
			report.Problem = err.Error()
			break
		}
		if _, err := Parse(raw, farFuture); err != nil {
			report.SchemaInvalid++
		}
	}
	chain := verifier.Report()
	report.Events, report.FirstSeq, report.LastSeq, report.LastHash = chain.Events, chain.FirstSeq, chain.LastSeq, chain.LastHash
	databaseHash := ""
	if db != nil {
		if err := db.QueryRowxContext(ctx, `SELECT last_seq FROM medlog_chain WHERE tenant_id = $1`, tenantID).Scan(&report.HeadSeq); err != nil {
			return report, fmt.Errorf("chain head: %w", err)
		}
		if err := db.QueryRowxContext(ctx, `
			SELECT COUNT(*) FILTER (WHERE hash IS NOT NULL AND shipped_at IS NULL),
			       COUNT(*) FILTER (WHERE status = 'set_aside'),
			       COUNT(*) FILTER (WHERE status = 'acknowledged'),
			       COUNT(*) FILTER (WHERE chain_seq > $2 AND COALESCE(shipped_at, received_time) NOT BETWEEN now() - interval '1 minute' AND now() + interval '1 minute'),
			       COUNT(*) FILTER (WHERE status = 'pending' AND created_at NOT BETWEEN now() - interval '1 minute' AND now() + interval '1 minute'),
			       COALESCE(MAX(hash) FILTER (WHERE chain_seq = $2), '')
			  FROM medlog_outbox WHERE tenant_id = $1`, tenantID, report.LastSeq).Scan(&report.Unshipped, &report.SetAside, &report.Acknowledged, &report.Missing, &report.Pending, &databaseHash); err != nil {
			return report, err
		}
		if err := db.QueryRowxContext(ctx, jobCoverageQuery, tenantID).Scan(&report.JobsWithoutStart, &report.FinishedJobsWithoutOutput); err != nil {
			return report, fmt.Errorf("job coverage: %w", err)
		}
	}
	switch {
	case report.Problem != "":
	case report.SchemaInvalid > 0:
		report.Problem = fmt.Sprintf("%d documents do not match the schema", report.SchemaInvalid)
	case db != nil && report.LastSeq > report.HeadSeq:
		report.Problem = fmt.Sprintf("Elasticsearch holds seq %d beyond the database head %d", report.LastSeq, report.HeadSeq)
	case db != nil && report.LastSeq > 0 && databaseHash != report.LastHash:
		report.Problem = fmt.Sprintf("event %d differs from the one the database chained", report.LastSeq)
	case report.Missing > 0:
		report.Problem = fmt.Sprintf("%d chained events are missing from Elasticsearch after seq %d", report.Missing, report.LastSeq)
	case report.Pending > 0:
		report.Problem = fmt.Sprintf("%d events wait for over a minute to enter the chain", report.Pending)
	case report.SetAside > 0:
		// A set-aside event has no place in the chain, so it leaves no gap: the
		// log lacks it until it is requeued. Once acknowledged, someone knows.
		report.Problem = fmt.Sprintf("%d events were set aside and are not in the chain", report.SetAside)
	case report.JobsWithoutStart > 0 || report.FinishedJobsWithoutOutput > 0:
		report.Problem = fmt.Sprintf("%d jobs have no inference-start and %d finished jobs have no human-output",
			report.JobsWithoutStart, report.FinishedJobsWithoutOutput)
	}
	report.OK = report.Problem == ""
	return report, nil
}

// jobCoverageQuery counts a tenant's processing jobs the log should hold but
// does not. Only jobs created since the tenant's first logged event count:
// older jobs were never logged, unless they finished later (back-filled).
const jobCoverageQuery = `
	WITH since AS (SELECT MIN(created_at) AS at FROM medlog_outbox WHERE tenant_id = $1)
	SELECT COUNT(*) FILTER (WHERE NOT EXISTS (
	           SELECT 1 FROM medlog_outbox o WHERE o.tenant_id = j.tenant_id AND o.run_id = j.id::text
	              AND o.event_type = 'inference-start')),
	       COUNT(*) FILTER (WHERE j.status::text IN ('completed', 'failed', 'skipped', 'cancelled') AND NOT EXISTS (
	           SELECT 1 FROM medlog_outbox o WHERE o.tenant_id = j.tenant_id AND o.run_id = j.id::text
	              AND o.event_type = 'human-output'))
	  FROM ingestion_processing_jobs j, since
	 WHERE j.tenant_id = $1 AND since.at IS NOT NULL AND j.created_at >= since.at`

// ElasticsearchSource reads a tenant's data stream in chain order with
// search_after.
type ElasticsearchSource struct {
	URL, Username, Password string
	TenantID                string
	Client                  *http.Client
	PageSize                int

	page  [][]byte
	after []any
	done  bool
}

// Next returns the next document.
func (s *ElasticsearchSource) Next(ctx context.Context) ([]byte, error) {
	if len(s.page) == 0 && !s.done {
		if err := s.fetch(ctx); err != nil {
			return nil, err
		}
	}
	if len(s.page) == 0 {
		return nil, nil
	}
	next := s.page[0]
	s.page = s.page[1:]
	return next, nil
}

func (s *ElasticsearchSource) fetch(ctx context.Context) error {
	size := s.PageSize
	if size <= 0 {
		size = 1000
	}
	query := map[string]any{
		"size":  size,
		"sort":  []any{map[string]any{"chain.seq": "asc"}},
		"query": map[string]any{"term": map[string]any{"tenant_id": s.TenantID}},
	}
	if s.after != nil {
		query["search_after"] = s.after
	}
	body, _ := json.Marshal(query)
	url := strings.TrimRight(s.URL, "/") + "/" + IndexName(s.TenantID) + "/_search"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	if s.Username != "" {
		request.SetBasicAuth(s.Username, s.Password)
	}
	client := s.Client
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("elasticsearch search: HTTP %d", response.StatusCode)
	}
	var result struct {
		Hits struct {
			Hits []struct {
				Source json.RawMessage `json:"_source"`
				Sort   []any           `json:"sort"`
			} `json:"hits"`
		} `json:"hits"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return err
	}
	hits := result.Hits.Hits
	if len(hits) < size {
		s.done = true
	}
	for _, hit := range hits {
		s.page = append(s.page, hit.Source)
	}
	if len(hits) > 0 {
		s.after = hits[len(hits)-1].Sort
	}
	return nil
}
