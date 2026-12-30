package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/reporttemplate/domain/entity"
	"api-pacs/module/reporttemplate/infrastructure/repository"
)

const (
	study    = "1.2.3"
	otherID  = "00000000-0000-4000-8000-000000000002"
	storedID = "00000000-0000-4000-8000-000000000001"
)

// studyService is study-service as the two routes of cardio-agent #1180 answer.
type studyService struct {
	mu       sync.Mutex
	resolved []map[string]any
	headers  []http.Header
	status   int
	study    string
	newerRun string
	answer   string // in place of the whole answer
	// noModality: the elements of one modality cannot be read.
	noModality bool
}

func (stub *studyService) start(t *testing.T) *StudyServiceElements {
	t.Helper()
	facts, err := os.ReadFile("../../domain/entity/testdata/three-vessels-left-main.json")
	require.NoError(t, err)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.mu.Lock()
		defer stub.mu.Unlock()
		stub.headers = append(stub.headers, r.Header.Clone())
		if stub.status != 0 {
			w.WriteHeader(stub.status)
			return
		}
		if r.URL.Path == "/models/report-elements" && r.URL.Query().Get("modality") == "angiogram" {
			if stub.noModality {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = io.WriteString(w, `{"schema":"pacs-ai-report-elements/1","models":[
				{"modelName":"DeepCORO-JEPA","modalities":["angiogram"],"configuredVersion":"2.2.9","origin":"model","elements":[{"id":"deepcoro-jepa.vessel.lad"},{"id":"deepcoro-jepa.dominance"}]}],
				"concepts":[{"id":"lvef"},{"id":"syntax_band"}],"rules":[{"id":"diseased_vessel_count"}]}`)
			return
		}
		if r.URL.Path == "/models/report-elements" {
			_, _ = io.WriteString(w, `{"schema":"pacs-ai-report-elements/1","models":[
				{"modelName":"DeepCORO-JEPA","modalities":["angiogram"],"configuredVersion":"2.2.9","origin":"model","elements":[{"id":"deepcoro-jepa.vessel.lad"},{"id":"deepcoro-jepa.dominance"}]},
				{"modelName":"PanEcho","configuredVersion":"1.3.0","origin":"model","elements":[{"id":"panecho.lvef"}]},
				{"modelName":"echo-sr-measurements","configuredVersion":"1.0.0","origin":"measured","elements":[{"id":"echo-sr.lvef"}]}],
				"concepts":[{"id":"lvef"},{"id":"syntax_band"}],"rules":[{"id":"diseased_vessel_count"}]}`)
			return
		}
		var body map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		body["path"] = r.URL.Path
		stub.resolved = append(stub.resolved, body)
		answer := strings.Replace(string(facts), `"studyInstanceUID": "1.2.3"`, `"studyInstanceUID": "`+stub.study+`"`, 1)
		if stub.newerRun != "" {
			answer = strings.ReplaceAll(answer, `"newerRun": null`, `"newerRun": `+stub.newerRun)
		}
		if stub.answer != "" {
			answer = stub.answer
		}
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(server.Close)
	if stub.study == "" {
		stub.study = study
	}
	return &StudyServiceElements{BaseURL: server.URL, OperatorToken: "synthetic", Client: server.Client()}
}

type results struct {
	// The workspaces the exam and the models were checked for.
	askedFor  *[]string
	hidden    bool
	accessErr error
	check     func(name, version string) error
	// The runs that read a part of the exam, and what was asked about.
	provisional    map[string]bool
	provisionalErr error
	provisionalOf  *[]string
	// The exam is known to have a PCI.
	pci bool
}

func (stub results) ProvisionalResults(_ context.Context, tenantID, studyInstanceUID string, jobIDs []string) (map[string]bool, bool, error) {
	if stub.provisionalOf != nil {
		*stub.provisionalOf = append(append(*stub.provisionalOf, tenantID, studyInstanceUID), jobIDs...)
	}
	return stub.provisional, stub.pci, stub.provisionalErr
}

func (stub results) RequireStudyVisible(_ context.Context, tenantID, _ string) error {
	if stub.askedFor != nil {
		*stub.askedFor = append(*stub.askedFor, tenantID)
	}
	if stub.hidden {
		return errors.New(apiError.MissingRecord)
	}
	return nil
}

func (stub results) RecordedModelAccess(_ context.Context, tenantID string, allow func(string) bool) (func(string, string) error, error) {
	if stub.askedFor != nil {
		*stub.askedFor = append(*stub.askedFor, tenantID)
	}
	if stub.check != nil || stub.accessErr != nil {
		return stub.check, stub.accessErr
	}
	return func(name, _ string) error {
		if !allow(name) {
			return errors.New(apiError.ForbiddenAccess)
		}
		return nil
	}, nil
}

// memory keeps rows; the SQL is tested against PostgreSQL in the repository.
type memory struct {
	mu sync.Mutex
	// The workspace of each read: the SQL of the real repository filters on it.
	readFor []string
	// The workspace of each row: a row is read in its own workspace only, as in SQL.
	tenants  map[string]string
	rows     map[string]repository.Row
	expected int
	audits   int
}

func (store *memory) audited(ctx context.Context, audit repository.Audit, id string, version int) error {
	store.mu.Lock()
	store.audits++
	store.mu.Unlock()
	return audit(ctx, nil, id, version)
}
func (store *memory) List(_ context.Context, _, userID string) ([]repository.Row, error) {
	rows := []repository.Row{}
	for _, row := range store.rows {
		if row.OwnerID == userID || row.Shared {
			rows = append(rows, row)
		}
	}
	return rows, nil
}
func (store *memory) Get(_ context.Context, tenantID, userID, id string) (repository.Row, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.readFor = append(store.readFor, tenantID)
	row, ok := store.rows[id]
	tenant := store.tenants[id]
	if tenant == "" {
		tenant = "t1" // a row a test put in place
	}
	if !ok || tenant != tenantID || (row.OwnerID != userID && !row.Shared) {
		return repository.Row{}, errors.New(apiError.MissingRecord)
	}
	return row, nil
}
func (store *memory) Create(ctx context.Context, tenantID string, row repository.Row, audit repository.Audit) (repository.Row, error) {
	row.ID, row.Version = storedID, 1
	if err := store.audited(ctx, audit, row.ID, 1); err != nil {
		return repository.Row{}, err
	}
	store.tenants[row.ID] = tenantID
	store.rows[row.ID] = row
	return row, nil
}
func (store *memory) Update(ctx context.Context, _ string, row repository.Row, expected int, audit repository.Audit) (repository.Row, error) {
	store.mu.Lock()
	store.expected = expected
	row.Version = expected + 1
	// A new version does not change who the template is shared with, as in SQL.
	shared := store.rows[row.ID].Shared
	store.mu.Unlock()
	if row.Shared != shared {
		return repository.Row{}, errors.New(apiError.ReportTemplateChanged)
	}
	if err := store.audited(ctx, audit, row.ID, row.Version); err != nil {
		return repository.Row{}, err
	}
	store.mu.Lock()
	store.rows[row.ID] = row
	store.mu.Unlock()
	return row, nil
}
func (store *memory) SetShared(ctx context.Context, _ string, row repository.Row, shared bool, audit repository.Audit) (repository.Row, error) {
	row.Shared = shared
	store.mu.Lock()
	store.rows[row.ID] = row
	store.mu.Unlock()
	return row, store.audited(ctx, audit, row.ID, row.Version)
}
func (store *memory) Delete(ctx context.Context, _, _, id string, audit repository.Audit) error {
	delete(store.rows, id)
	return store.audited(ctx, audit, id, 1)
}
func (store *memory) Versions(context.Context, string, string, string) ([]repository.VersionRow, error) {
	return nil, nil
}

func (store *memory) LogUse(ctx context.Context, id string, version int, audit repository.Audit) error {
	return store.audited(ctx, audit, id, version)
}

type auditLog struct {
	mu      sync.Mutex
	events  []medlog.ReportTemplateEvent
	tenants []string
	err     error
}

// A write with a context that has ended fails, as the database's does.
func (log *auditLog) LogReportTemplateIn(ctx context.Context, _ sqlx.ExecerContext, tenantID string, event medlog.ReportTemplateEvent, _ time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	log.events, log.tenants = append(log.events, event), append(log.tenants, tenantID)
	return log.err
}

type fixture struct {
	*ReportTemplateService
	stub  *studyService
	store *memory
	log   *auditLog
}

func newFixture(t *testing.T) fixture {
	stub, store, log := &studyService{}, &memory{rows: map[string]repository.Row{}, tenants: map[string]string{}}, &auditLog{}
	return fixture{&ReportTemplateService{Repository: store, Elements: stub.start(t), Results: results{}, Audit: log}, stub, store, log}
}

func member(user string) Actor {
	return Actor{TenantID: "t1", UserID: user, CanUse: true, CanShare: true}
}

// managing is a member who also holds report_templates.manage.
func managing(user string) Actor {
	actor := member(user)
	actor.CanManage = true
	return actor
}

func limited(models ...string) Actor {
	actor := member("u1")
	actor.AllowModel = func(id string) bool {
		for _, model := range models {
			if model == id {
				return true
			}
		}
		return false
	}
	actor.AllowModelName = func(string) bool { return true }
	return actor
}

func draft(phrase string, elements ...string) Draft {
	items := []entity.Item{}
	for _, id := range elements {
		items = append(items, entity.Item{Type: entity.ItemElement, Element: id}, entity.Item{Type: entity.ItemBreak})
	}
	return Draft{Name: entity.Text{FR: "Test"}, DotPhrase: phrase,
		Content: entity.Content{Sections: []entity.Section{{ID: "s", Title: entity.Text{FR: "Résultats"}, Content: items}}}}
}

func TestTheServerDecidesWhichModelsAreRead(t *testing.T) {
	ctx := context.Background()
	fixture := newFixture(t)
	_, err := fixture.Resolve(ctx, member("u1"), study, []string{"lvef"})
	require.NoError(t, err)
	_, err = fixture.Resolve(ctx, limited("PanEcho"), study, []string{"lvef"})
	require.NoError(t, err)
	_, err = fixture.Resolve(ctx, limited(), study, []string{"lvef"})
	require.NoError(t, err)
	require.Equal(t, "all", fixture.stub.resolved[0]["models"])
	require.Equal(t, []any{"PanEcho"}, fixture.stub.resolved[1]["models"])
	require.Equal(t, []any{}, fixture.stub.resolved[2]["models"], "no model is an empty list, never \"all\"")
	require.Equal(t, "/studies/1.2.3/report-elements/resolve", fixture.stub.resolved[0]["path"])
	require.Equal(t, "t1", fixture.stub.headers[0].Get("X-Tenant-ID"))
	require.Equal(t, "Bearer synthetic", fixture.stub.headers[0].Get("Authorization"))
}

func TestModelAccessFailsClosed(t *testing.T) {
	ctx := context.Background()
	fixture := newFixture(t)
	fixture.Results = results{accessErr: errors.New(apiError.AccessUnavailable)}
	_, err := fixture.Resolve(ctx, limited("PanEcho"), study, []string{"lvef"})
	require.EqualError(t, err, apiError.AccessUnavailable)
	_, err = fixture.Library(ctx, limited("PanEcho"), "")
	require.EqualError(t, err, apiError.AccessUnavailable)
	require.Empty(t, fixture.stub.resolved)

	fixture.Results = results{check: func(string, string) error { return errors.New(apiError.AccessUnavailable) }}
	_, err = fixture.Resolve(ctx, limited("PanEcho"), study, []string{"lvef"})
	require.NoError(t, err)
	require.Equal(t, []any{}, fixture.stub.resolved[0]["models"], "a model that cannot be decided is left out")

	half := limited("PanEcho")
	half.AllowModelName = nil
	_, err = fixture.Resolve(ctx, half, study, []string{"lvef"})
	require.EqualError(t, err, apiError.AccessUnavailable)
}

func TestLibraryLeavesOutTheModelsOfOtherRoles(t *testing.T) {
	fixture := newFixture(t)
	names := func(actor Actor) (string, map[string]any) {
		raw, err := fixture.Library(context.Background(), actor, "")
		require.NoError(t, err)
		var body map[string]any
		require.NoError(t, json.Unmarshal(raw, &body))
		out := []string{}
		for _, model := range body["models"].([]any) {
			out = append(out, model.(map[string]any)["modelName"].(string))
		}
		return strings.Join(out, " "), body
	}
	all, _ := names(member("u1"))
	require.Equal(t, "DeepCORO-JEPA PanEcho echo-sr-measurements", all)
	some, body := names(limited("PanEcho"))
	require.Equal(t, "PanEcho echo-sr-measurements", some, "measured values are for every role")
	require.Len(t, body["concepts"], 2)
}

func TestAStudyTheUserMayNotReadIsMissing(t *testing.T) {
	fixture := newFixture(t)
	fixture.Results = results{hidden: true}
	_, err := fixture.Resolve(context.Background(), member("u1"), study, []string{"lvef"})
	require.EqualError(t, err, apiError.MissingRecord)
	_, err = fixture.Render(context.Background(), member("u1"), "builtin-coro", study, nil)
	require.EqualError(t, err, apiError.MissingRecord)
	require.Empty(t, fixture.stub.resolved, "study-service is not asked")
	for _, uid := range []string{"", "../x", "1.2.3/../4", strings.Repeat("1", 65)} {
		_, err = newFixture(t).Resolve(context.Background(), member("u1"), uid, []string{"lvef"})
		require.EqualError(t, err, apiError.InvalidPayload, uid)
	}
}

func TestRenderFillsTheBuiltInTemplate(t *testing.T) {
	fixture := newFixture(t)
	report, err := fixture.Render(context.Background(), member("u1"), "builtin-coro", study, map[string]entity.Answer{"access": {Option: "right-radial"}})
	require.NoError(t, err)
	require.Equal(t, study, report.StudyInstanceUID)
	require.Equal(t, ".coro", report.Template.DotPhrase)
	require.Len(t, report.Sections, 4)
	require.Len(t, report.Pending, 3)
	require.Equal(t, "IVA", report.Sections[1].Sentences[1].Label.FR)
	require.Zero(t, fixture.store.audits, "nothing is stored")

	_, err = fixture.Render(context.Background(), member("u1"), "builtin-coro", study, map[string]entity.Answer{"access": {Option: "x"}})
	require.Error(t, err)
}

func TestRenderRefusesTheValuesOfAnotherStudy(t *testing.T) {
	fixture := newFixture(t)
	fixture.stub.study = "9.9.9"
	_, err := fixture.Render(context.Background(), member("u1"), "builtin-coro", study, nil)
	require.EqualError(t, err, apiError.ReportElementsUnavailable)
}

func TestStudyServiceWithoutTheRegistry(t *testing.T) {
	for _, status := range []int{404, 401, 422, 500} {
		fixture := newFixture(t)
		fixture.stub.status = status
		_, err := fixture.Render(context.Background(), member("u1"), "builtin-coro", study, nil)
		require.EqualError(t, err, apiError.ReportElementsUnavailable)
		_, err = fixture.Create(context.Background(), member("u1"), draft(".mien", "lvef"))
		require.EqualError(t, err, apiError.ReportElementsUnavailable)
	}
}

func TestElementsMustExistWhenTheyAreAdded(t *testing.T) {
	ctx := context.Background()
	fixture := newFixture(t)
	_, err := fixture.Create(ctx, member("u1"), draft(".mien", "lvef", "old.element"))
	var unknown *UnknownElementError
	require.True(t, errors.As(err, &unknown))
	require.Equal(t, "old.element", unknown.Element)

	// The registry dropped an element since the template was saved: the rest can still be edited.
	stored := draft(".mien", "old.element")
	content, _ := json.Marshal(stored.Content)
	fixture.store.rows[storedID] = repository.Row{ID: storedID, OwnerID: "u1", NameFR: "Test", DotPhrase: ".mien", Version: 4, Content: content}
	changed := draft(".mien", "old.element", "lvef")
	changed.Version = 4
	saved, err := fixture.Update(ctx, member("u1"), storedID, changed)
	require.NoError(t, err)
	require.Equal(t, 5, saved.Version)
	require.Equal(t, 4, fixture.store.expected)
	report, err := fixture.Render(ctx, member("u1"), storedID, study, nil)
	require.NoError(t, err)
	require.Equal(t, "non évalué", report.Sections[0].Sentences[0].Text.FR)
}

// A report open in a viewer while the server was updated holds an answer that .coro no longer offers.
func TestAReportBegunWithARemovedOptionKeepsItsWords(t *testing.T) {
	fixture := newFixture(t)
	for option, want := range map[string]entity.Text{
		"asa-clopidogrel": {FR: "AAS et clopidogrel", EN: "ASA and clopidogrel"},
		"asa-ticagrelor":  {FR: "AAS et ticagrélor", EN: "ASA and ticagrelor"},
	} {
		report, err := fixture.Render(context.Background(), member("u1"), "builtin-coro", study, map[string]entity.Answer{
			"access": {Option: "right-radial"}, "complication": {Option: "none"}, "treatment": {Option: "pci"}, "antiplatelet": {Option: option}})
		require.NoError(t, err)
		require.Empty(t, report.Pending, "it is not asked again")
		require.Equal(t, 1, report.Template.Version)
		recommendation := report.Sections[len(report.Sections)-1]
		require.Equal(t, want, recommendation.Sentences[1].Text)
	}
	// A new report is not offered it.
	report, err := fixture.Render(context.Background(), member("u1"), "builtin-coro", study, nil)
	require.NoError(t, err)
	require.Equal(t, 2, report.Template.Version)
	_, err = fixture.Render(context.Background(), member("u1"), "builtin-coro", study, map[string]entity.Answer{"antithrombotic": {Option: "asa-clopidogrel"}})
	require.Error(t, err)
}

// The questions of the first .coro were on the screen when the server was updated, and are answered after.
func TestAReportAskedBeforeTheUpdateIsAnsweredAfter(t *testing.T) {
	fixture := newFixture(t)
	render := func(more map[string]entity.Answer) (entity.Report, error) {
		answers := map[string]entity.Answer{"access": {Option: "right-radial"}, "complication": {Option: "none"}, "treatment": {Option: "cabg"}}
		for id, answer := range more {
			answers[id] = answer
		}
		return fixture.Render(context.Background(), member("u1"), "builtin-coro", study, answers)
	}
	for name, tc := range map[string]struct {
		answer entity.Answer
		want   entity.Text
		state  string
	}{
		"an option still offered": {entity.Answer{Option: "asa"}, entity.Text{FR: "AAS seul en attendant", EN: "ASA alone for now"}, entity.SentenceWritten},
		"unchanged":               {entity.Answer{Option: "unchanged"}, entity.Text{FR: "Traitement antiplaquettaire inchangé", EN: "Antiplatelet treatment unchanged"}, entity.SentenceWritten},
		"a removed option":        {entity.Answer{Option: "asa-clopidogrel"}, entity.Text{FR: "AAS et clopidogrel", EN: "ASA and clopidogrel"}, entity.SentenceWritten},
		"own words":               {entity.Answer{Text: "AAS 6 semaines"}, entity.Text{FR: "AAS 6 semaines", EN: "AAS 6 semaines"}, entity.SentenceWritten},
		"skipped":                 {entity.Answer{Skipped: true}, entity.Text{FR: "non précisé", EN: "not specified"}, entity.SentenceNotSpecified},
	} {
		t.Run(name, func(t *testing.T) {
			report, err := render(map[string]entity.Answer{"antiplatelet": tc.answer})
			require.NoError(t, err)
			require.Empty(t, report.Pending)
			line := report.Sections[len(report.Sections)-1].Sentences[1]
			require.Equal(t, tc.want, line.Text)
			require.Equal(t, tc.state, line.State)
		})
	}
	// Left without an answer: the report goes on with the present version and asks its question.
	report, err := render(nil)
	require.NoError(t, err)
	require.Len(t, report.Pending, 1)
	require.Equal(t, "antithrombotic", report.Pending[0].ID)
	// Two treatments for one line: neither is chosen for the user.
	_, err = render(map[string]entity.Answer{"antiplatelet": {Option: "asa"}, "antithrombotic": {Option: "asa-prasugrel-12m"}})
	var refused *entity.InvalidError
	require.True(t, errors.As(err, &refused))
}

func TestABuiltInDotPhraseIsTaken(t *testing.T) {
	fixture := newFixture(t)
	_, err := fixture.Create(context.Background(), member("u1"), draft("CORO", "lvef"))
	var taken *repository.DotPhraseTakenError
	require.True(t, errors.As(err, &taken))
	require.Equal(t, "Coronarographie diagnostique", taken.Name.FR)
	_, err = fixture.Duplicate(context.Background(), member("u1"), "builtin-coro", entity.Text{FR: "Ma coro"}, ".coro")
	require.True(t, errors.As(err, &taken))
	copied, err := fixture.Duplicate(context.Background(), member("u1"), "builtin-coro", entity.Text{FR: "Ma coro"}, ".macoro")
	require.NoError(t, err)
	require.Len(t, copied.Content.Sections, 5)
	require.Equal(t, entity.OriginMine, copied.Origin)
	require.False(t, copied.Shared)
}

func TestWhoMayChangeATemplate(t *testing.T) {
	ctx := context.Background()
	fixture := newFixture(t)
	content, _ := json.Marshal(draft(".x1", "lvef").Content)
	row := func(shared bool) repository.Row {
		return repository.Row{ID: storedID, OwnerID: "u1", NameFR: "Test", DotPhrase: ".x1", Version: 1, Shared: shared, Content: content}
	}
	fixture.store.rows[storedID] = row(false)
	forbidden, missing := apiError.ForbiddenAccess, apiError.MissingRecord

	_, err := fixture.Get(ctx, member("u2"), storedID)
	require.EqualError(t, err, missing, "a private template of another member does not exist")
	noShare := member("u1")
	noShare.CanShare = false
	_, err = fixture.Share(ctx, noShare, storedID, true)
	require.EqualError(t, err, forbidden)
	shared, err := fixture.Share(ctx, member("u1"), storedID, true)
	require.NoError(t, err)
	require.True(t, shared.Shared)

	seen, err := fixture.Get(ctx, member("u2"), storedID)
	require.NoError(t, err)
	require.Equal(t, entity.OriginWorkspace, seen.Origin)
	require.False(t, seen.CanEdit)
	require.False(t, seen.CanUnshare)
	_, err = fixture.Update(ctx, member("u2"), storedID, draft(".x1", "lvef"))
	require.EqualError(t, err, forbidden)
	require.EqualError(t, fixture.Delete(ctx, member("u2"), storedID), forbidden)
	_, err = fixture.Versions(ctx, member("u2"), storedID)
	require.EqualError(t, err, forbidden)
	_, err = fixture.Share(ctx, member("u2"), storedID, false)
	require.EqualError(t, err, forbidden)

	manager := member("u3")
	manager.CanManage = true
	_, err = fixture.Update(ctx, manager, storedID, draft(".x1", "lvef"))
	require.EqualError(t, err, forbidden, "a manager unshares, and does not edit")
	unshared, err := fixture.Share(ctx, manager, storedID, false)
	require.NoError(t, err)
	require.False(t, unshared.Shared)
	require.Nil(t, unshared.Content)
	_, err = fixture.Share(ctx, manager, storedID, true)
	require.EqualError(t, err, missing)

	for _, change := range []func() error{
		func() error { _, err := fixture.Update(ctx, member("u1"), "builtin-coro", draft(".x2")); return err },
		func() error { _, err := fixture.Share(ctx, manager, "builtin-coro", false); return err },
		func() error { return fixture.Delete(ctx, member("u1"), "builtin-coro") },
	} {
		require.EqualError(t, change(), forbidden, "built-in templates are read-only")
	}
	require.EqualError(t, fixture.Delete(ctx, member("u1"), otherID), missing)
	require.EqualError(t, fixture.Delete(ctx, member("u1"), "x'"), missing)

	require.NoError(t, fixture.Delete(ctx, member("u1"), storedID))
	actions := []string{}
	for _, event := range fixture.log.events {
		actions = append(actions, event.UserID+" "+event.Action)
	}
	require.Equal(t, []string{"u1 shared", "u3 unshared", "u1 deleted"}, actions)
}

func TestNoChangeWithoutItsAuditEvent(t *testing.T) {
	fixture := newFixture(t)
	fixture.log.err = errors.New("outbox")
	_, err := fixture.Create(context.Background(), member("u1"), draft(".x1", "lvef"))
	require.EqualError(t, err, apiError.ReportTemplateAuditUnavailable)
	fixture.Audit = nil
	_, err = fixture.Create(context.Background(), member("u1"), draft(".x1", "lvef"))
	require.EqualError(t, err, apiError.ReportTemplateAuditUnavailable)
	require.Empty(t, fixture.store.rows)
}

func TestEveryMethodNeedsThePermission(t *testing.T) {
	ctx := context.Background()
	fixture := newFixture(t)
	for want, actor := range map[string]Actor{apiError.ForbiddenAccess: {TenantID: "t1", UserID: "u1"}, apiError.UnauthorizedAccess: {UserID: "u1", CanUse: true}} {
		errs := []error{fixture.Delete(ctx, actor, storedID)}
		add := func(_ any, err error) { errs = append(errs, err) }
		add(fixture.List(ctx, actor))
		add(fixture.Get(ctx, actor, "builtin-coro"))
		add(fixture.Create(ctx, actor, draft(".x1")))
		add(fixture.Duplicate(ctx, actor, "builtin-coro", entity.Text{FR: "a"}, ".x1"))
		add(fixture.Update(ctx, actor, storedID, draft(".x1")))
		add(fixture.Share(ctx, actor, storedID, true))
		add(fixture.Versions(ctx, actor, storedID))
		add(fixture.Library(ctx, actor, ""))
		add(fixture.Resolve(ctx, actor, study, []string{"lvef"}))
		add(fixture.Render(ctx, actor, "builtin-coro", study, nil))
		for index, err := range errs {
			require.EqualError(t, err, want, index)
		}
	}
	require.Empty(t, fixture.stub.headers)
}

func TestListHasTheBuiltInTemplatesWithoutContent(t *testing.T) {
	templates, err := newFixture(t).List(context.Background(), member("u1"))
	require.NoError(t, err)
	require.Len(t, templates, 1)
	require.Equal(t, entity.OriginBuiltIn, templates[0].Origin)
	require.Nil(t, templates[0].Content)
	require.False(t, templates[0].CanEdit)
}

// The registry may answer from a run of another version than the configured one.
func TestAValueOfAVersionTheRoleMayNotSeeIsNotShown(t *testing.T) {
	ctx := context.Background()
	fixture := newFixture(t)
	fixture.Results = results{check: func(name, version string) error {
		if name == "DeepCORO-JEPA" && version != "2.2.9" { // the stored run is a 2.2.10
			return errors.New(apiError.ForbiddenAccess)
		}
		return nil
	}}
	raw, err := fixture.Resolve(ctx, limited("DeepCORO-JEPA"), study, []string{"deepcoro-jepa.vessel.lad"})
	require.NoError(t, err)
	require.NotContains(t, string(raw), "IVA proximale")
	require.NotContains(t, string(raw), "2.2.10")
	require.NotContains(t, string(raw), "alternatives", "they carry the source of other runs")
	require.Contains(t, string(raw), "deepcoro-jepa.vessel.lad")
	report, err := fixture.Render(ctx, limited("DeepCORO-JEPA"), "builtin-coro", study, nil)
	require.NoError(t, err)
	require.Equal(t, entity.SentenceNotAssessed, report.Sections[1].Sentences[1].State)
	require.Contains(t, report.Sections[1].Sentences[1].Text.FR, "non évalué")
}

// A concept without a value has no source to check: neither its reason nor its skipped sources name a version.
func TestAConceptWithoutAValueDoesNotNameAVersion(t *testing.T) {
	ctx := context.Background()
	fixture := newFixture(t)
	fixture.stub.answer = `{"studyInstanceUID":"1.2.3","elements":[{"id":"syntax_band","concept":"syntax_band","label":{"fr":"Catégorie","en":"Band"},
		"state":"not_assessed","source":null,"sentence":{"fr":"Catégorie : non évalué (DeepCORO-SYNTAX 6.0.0 n'est pas décrit pour les rapports).","en":"Band: not assessed (DeepCORO-SYNTAX 6.0.0 is not described for reports)."},
		"reason":{"code":"version_not_declared","fr":"DeepCORO-SYNTAX 6.0.0 n'est pas décrit pour les rapports","en":"DeepCORO-SYNTAX 6.0.0 is not described for reports"},
		"skipped":[{"id":"deepcoro-syntax.band","code":"version_not_declared","fr":"DeepCORO-SYNTAX 6.0.0 n'est pas décrit pour les rapports","en":"x"}]}]}`
	raw, err := fixture.Resolve(ctx, limited("DeepCORO-SYNTAX"), study, []string{"syntax_band"})
	require.NoError(t, err)
	require.NotContains(t, string(raw), "6.0.0")
	require.Contains(t, string(raw), "aucune source n'a de valeur")
	report, err := fixture.Render(ctx, limited("DeepCORO-SYNTAX"), "builtin-coro", study, nil)
	require.NoError(t, err)
	require.Equal(t, "non évalué", report.Sections[2].Sentences[1].Text.FR)
	whole, err := fixture.Resolve(ctx, member("u1"), study, []string{"syntax_band"})
	require.NoError(t, err)
	require.Contains(t, string(whole), "6.0.0", "a role without a limit is told")
}

// That a run of a version hidden from the role exists, and how it ended, is not for that role.
func TestANewerRunOfAVersionTheRoleMayNotSeeIsNotSaid(t *testing.T) {
	ctx := context.Background()
	fixture := newFixture(t)
	fixture.stub.newerRun = `{"status":"failed","startedAt":"2026-12-24T09:58:00-05:00","completedAt":null,"modelVersion":"2.3.0"}`
	newerRun := func(actor Actor) (string, *entity.NewerRun) {
		raw, err := fixture.Resolve(ctx, actor, study, []string{"deepcoro-jepa.vessel.lad"})
		require.NoError(t, err)
		report, err := fixture.Render(ctx, actor, "builtin-coro", study, nil)
		require.NoError(t, err)
		lad := report.Sections[1].Sentences[1]
		require.Contains(t, lad.Text.FR, "proximale sévère", "the value itself stays")
		require.Equal(t, "2.2.10", lad.Source.ModelVersion)
		return string(raw), lad.Source.NewerRun
	}
	_, shown := newerRun(member("u1"))
	require.Equal(t, "failed", shown.Status)
	_, shown = newerRun(limited("DeepCORO-JEPA"))
	require.Equal(t, "2.3.0", shown.ModelVersion)

	fixture.Results = results{check: func(_, version string) error {
		if version == "2.3.0" {
			return errors.New(apiError.ForbiddenAccess)
		}
		return nil
	}}
	raw, hidden := newerRun(limited("DeepCORO-JEPA"))
	require.Nil(t, hidden)
	require.NotContains(t, raw, "2.3.0")
	require.NotContains(t, raw, "2026-12-24")
	require.Contains(t, raw, "classificateur d'angiographie", "the rest of the source is untouched")
}
