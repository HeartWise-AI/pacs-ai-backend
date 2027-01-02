// Package service keeps report templates and fills them for one study.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"

	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/reporttemplate/domain/entity"
	"api-pacs/module/reporttemplate/infrastructure/repository"
)

var (
	templateIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	dicomUIDPattern   = regexp.MustCompile(`^[0-9]+(\.[0-9]+)*$`)
)

// Repository stores templates.
type Repository interface {
	List(ctx context.Context, tenantID, userID string) ([]repository.Row, error)
	Get(ctx context.Context, tenantID, userID, id string) (repository.Row, error)
	Create(ctx context.Context, tenantID string, data repository.Row, audit repository.Audit) (repository.Row, error)
	Update(ctx context.Context, tenantID string, data repository.Row, expected int, audit repository.Audit) (repository.Row, error)
	SetShared(ctx context.Context, tenantID string, row repository.Row, shared bool, audit repository.Audit) (repository.Row, error)
	Delete(ctx context.Context, tenantID, ownerID, id string, audit repository.Audit) error
	Versions(ctx context.Context, tenantID, ownerID, id string) ([]repository.VersionRow, error)
	LogUse(ctx context.Context, templateID string, version int, audit repository.Audit) error
}

// Elements reads the report element registry.
type Elements interface {
	Library(ctx context.Context, tenantID, modality string) (json.RawMessage, error)
	Resolve(ctx context.Context, tenantID, studyInstanceUID string, ids []string, models any) (json.RawMessage, error)
}

// Results answers what the stored-results routes decide: which models a role
// may see and which studies a user may read.
type Results interface {
	RecordedModelAccess(ctx context.Context, tenantID string, allow func(modelID string) bool) (func(modelName, modelVersion string) error, error)
	RequireStudyVisible(ctx context.Context, tenantID, studyInstanceUID string) error
	// ProvisionalResults are, of these runs of one exam, those that read a part of it only.
	// pci says that the exam has a PCI; false when nothing says so.
	ProvisionalResults(ctx context.Context, tenantID, studyInstanceUID string, jobIDs []string) (provisional map[string]bool, pci bool, err error)
}

// Audit writes a change of a template in the AI usage log.
type Audit interface {
	LogReportTemplateIn(ctx context.Context, exec sqlx.ExecerContext, tenantID string, event medlog.ReportTemplateEvent, at time.Time) error
}

// Actor is the authenticated user. Everything in it comes from the session.
type Actor struct {
	TenantID  string
	UserID    string
	CanUse    bool
	CanShare  bool
	CanManage bool
	// AllowModel and AllowModelName are nil only for a user who may see every model.
	AllowModel     func(modelID string) bool
	AllowModelName func(name string) bool
}

// Draft is what a user saves.
type Draft struct {
	Name      entity.Text    `json:"name"`
	DotPhrase string         `json:"dotPhrase"`
	ExamType  string         `json:"examType"`
	Content   entity.Content `json:"content"`
	// Version is the version that was edited (update only).
	Version int `json:"version"`
}

// Version is one saved version of a template.
type Version struct {
	Version   int            `json:"version"`
	Name      entity.Text    `json:"name"`
	Content   entity.Content `json:"content"`
	CreatedAt time.Time      `json:"createdAt"`
}

// ReportTemplateService keeps report templates. Every method needs report_templates.use.
type ReportTemplateService struct {
	Repository Repository
	Elements   Elements
	Results    Results
	Audit      Audit
	// Fields writes AI fields with the chat model; nil when the chat is not configured.
	Fields FieldWriter
	Now    func() time.Time

	fieldsMu       sync.Mutex
	fieldsInFlight map[string]int
}

func (service *ReportTemplateService) now() time.Time {
	if service.Now != nil {
		return service.Now()
	}
	return time.Now()
}

func (actor Actor) check() error {
	if strings.TrimSpace(actor.TenantID) == "" || strings.TrimSpace(actor.UserID) == "" {
		return errors.New(apiError.UnauthorizedAccess)
	}
	if !actor.CanUse {
		return errors.New(apiError.ForbiddenAccess)
	}
	return nil
}

func (service *ReportTemplateService) audit(actor Actor, action string) repository.Audit {
	return func(ctx context.Context, exec sqlx.ExecerContext, id string, version int) error {
		if service.Audit == nil {
			return errors.New(apiError.ReportTemplateAuditUnavailable)
		}
		if err := service.Audit.LogReportTemplateIn(ctx, exec, actor.TenantID, medlog.ReportTemplateEvent{
			UserID: actor.UserID, TemplateID: id, Action: action, Version: version}, service.now()); err != nil {
			log.Printf("[report templates] %s of %s rolled back: cannot log it in MedLog: %v", action, id, err)
			return errors.New(apiError.ReportTemplateAuditUnavailable)
		}
		return nil
	}
}

func view(actor Actor, row repository.Row, full bool) (entity.Template, error) {
	mine := row.OwnerID == actor.UserID
	template := entity.Template{
		ID: row.ID, Origin: entity.OriginWorkspace, Name: entity.Text{FR: row.NameFR, EN: row.NameEN}, DotPhrase: row.DotPhrase,
		ExamType: row.ExamType, Shared: row.Shared, Version: row.Version, Languages: []string{},
		CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC(), CanEdit: mine, CanUnshare: row.Shared && (mine || actor.CanManage),
	}
	if mine {
		template.Origin = entity.OriginMine
	}
	if row.Languages != "" {
		template.Languages = strings.Split(row.Languages, ",")
	}
	if full {
		content, err := entity.DecodeContent(row.Content)
		if err != nil {
			return entity.Template{}, errors.New(apiError.DatabaseError)
		}
		template.Content = &content
	}
	return template, nil
}

// List returns the user's templates, those of the workspace and the built-in
// ones, without their content.
func (service *ReportTemplateService) List(ctx context.Context, actor Actor) ([]entity.Template, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	rows, err := service.Repository.List(ctx, actor.TenantID, actor.UserID)
	if err != nil {
		return nil, err
	}
	templates := make([]entity.Template, 0, len(rows)+1)
	for _, row := range rows {
		template, err := view(actor, row, false)
		if err != nil {
			return nil, err
		}
		templates = append(templates, template)
	}
	for _, template := range entity.BuiltInTemplates() {
		template.Content = nil
		templates = append(templates, template)
	}
	return templates, nil
}

func (service *ReportTemplateService) row(ctx context.Context, actor Actor, id string) (repository.Row, error) {
	if !templateIDPattern.MatchString(id) {
		return repository.Row{}, errors.New(apiError.MissingRecord)
	}
	return service.Repository.Get(ctx, actor.TenantID, actor.UserID, id)
}

// ownRow is row for a change: a built-in or somebody else's template is refused.
func (service *ReportTemplateService) ownRow(ctx context.Context, actor Actor, id string) (repository.Row, error) {
	if err := actor.check(); err != nil {
		return repository.Row{}, err
	}
	if _, builtIn := entity.BuiltInTemplate(id); builtIn {
		return repository.Row{}, errors.New(apiError.ForbiddenAccess)
	}
	row, err := service.row(ctx, actor, id)
	if err == nil && row.OwnerID != actor.UserID {
		err = errors.New(apiError.ForbiddenAccess)
	}
	return row, err
}

// Get returns one template with its content.
func (service *ReportTemplateService) Get(ctx context.Context, actor Actor, id string) (entity.Template, error) {
	if err := actor.check(); err != nil {
		return entity.Template{}, err
	}
	if template, ok := entity.BuiltInTemplate(id); ok {
		return template, nil
	}
	row, err := service.row(ctx, actor, id)
	if err != nil {
		return entity.Template{}, err
	}
	return view(actor, row, true)
}

// checked validates a draft. Element ids that are not in known must be in the
// registry; one that the registry dropped later stays in the template that has it.
func (service *ReportTemplateService) checked(ctx context.Context, actor Actor, draft Draft, phrase string, known []string) (repository.Row, error) {
	row := repository.Row{OwnerID: actor.UserID}
	name, err := entity.NormalizeName(draft.Name)
	if err != nil {
		return row, err
	}
	if row.DotPhrase, err = entity.NormalizeDotPhrase(draft.DotPhrase); err != nil {
		return row, err
	}
	if row.ExamType, err = entity.NormalizeExamType(draft.ExamType); err != nil {
		return row, err
	}
	if err := draft.Content.Validate(); err != nil {
		return row, err
	}
	if row.DotPhrase != phrase {
		for _, builtIn := range entity.BuiltInTemplates() {
			if builtIn.DotPhrase == row.DotPhrase {
				return row, &repository.DotPhraseTakenError{Name: builtIn.Name}
			}
		}
	}
	if err := service.requireElements(ctx, actor, draft.Content.ElementIDs(), known); err != nil {
		return row, err
	}
	row.NameFR, row.NameEN = name.FR, name.EN
	row.Languages = strings.Join(entity.Languages(draft.Content), ",")
	row.Content, err = json.Marshal(draft.Content)
	return row, err
}

func (service *ReportTemplateService) requireElements(ctx context.Context, actor Actor, ids, known []string) error {
	accepted := map[string]bool{}
	for _, id := range known {
		accepted[id] = true
	}
	added := []string{}
	for _, id := range ids {
		if !accepted[id] {
			added = append(added, id)
		}
	}
	if len(added) == 0 {
		return nil
	}
	raw, err := service.Elements.Library(ctx, actor.TenantID, "")
	if err != nil {
		return err
	}
	registry, err := decodeLibrary(raw)
	if err != nil {
		return err
	}
	for _, id := range added {
		if !registry.has(id) {
			return &UnknownElementError{Element: id}
		}
	}
	return nil
}

// UnknownElementError names the element the registry does not have.
type UnknownElementError struct{ Element string }

func (*UnknownElementError) Error() string { return apiError.ReportElementUnknown }

// Create stores a private template of the user.
func (service *ReportTemplateService) Create(ctx context.Context, actor Actor, draft Draft) (entity.Template, error) {
	if err := actor.check(); err != nil {
		return entity.Template{}, err
	}
	return service.create(ctx, actor, draft, nil)
}

func (service *ReportTemplateService) create(ctx context.Context, actor Actor, draft Draft, known []string) (entity.Template, error) {
	row, err := service.checked(ctx, actor, draft, "", known)
	if err != nil {
		return entity.Template{}, err
	}
	stored, err := service.Repository.Create(ctx, actor.TenantID, row, service.audit(actor, medlog.TemplateCreated))
	if err != nil {
		return entity.Template{}, err
	}
	return view(actor, stored, true)
}

// Duplicate copies a template the user may read into one of their own.
func (service *ReportTemplateService) Duplicate(ctx context.Context, actor Actor, id string, name entity.Text, dotPhrase string) (entity.Template, error) {
	source, err := service.Get(ctx, actor, id)
	if err != nil {
		return entity.Template{}, err
	}
	return service.create(ctx, actor, Draft{Name: name, DotPhrase: dotPhrase, ExamType: source.ExamType, Content: *source.Content},
		source.Content.ElementIDs())
}

// Update saves a new version of the user's own template.
func (service *ReportTemplateService) Update(ctx context.Context, actor Actor, id string, draft Draft) (entity.Template, error) {
	stored, err := service.ownRow(ctx, actor, id)
	if err != nil {
		return entity.Template{}, err
	}
	if stored.Version != draft.Version {
		// The comparison below must be with the version that was edited, not with another
		// one: the repository checks the same version again when it saves.
		return entity.Template{}, errors.New(apiError.ReportTemplateChanged)
	}
	before, err := entity.DecodeContent(stored.Content)
	if err != nil {
		return entity.Template{}, errors.New(apiError.DatabaseError)
	}
	row, err := service.checked(ctx, actor, draft, stored.DotPhrase, before.ElementIDs())
	if err != nil {
		return entity.Template{}, err
	}
	row.ID, row.Shared = stored.ID, stored.Shared
	audit := service.audit(actor, medlog.TemplateUpdated)
	if after, err := entity.DecodeContent(row.Content); err != nil {
		return entity.Template{}, errors.New(apiError.DatabaseError)
	} else if stored.Shared && !sameAIReading(before, after) {
		// What the model reads for every member who uses the template changes: it is
		// publishing, and is logged as such. Taking every AI field out publishes nothing.
		if holdsAIField(after) && !actor.CanManage {
			return entity.Template{}, errors.New(apiError.ReportTemplateAIShare)
		}
		changed := service.audit(actor, medlog.TemplateAIPromptChanged)
		audit = func(ctx context.Context, exec sqlx.ExecerContext, id string, version int) error {
			if err := changed(ctx, exec, id, version); err != nil {
				return err
			}
			return service.audit(actor, medlog.TemplateUpdated)(ctx, exec, id, version)
		}
	}
	saved, err := service.Repository.Update(ctx, actor.TenantID, row, draft.Version, audit)
	if err != nil {
		return entity.Template{}, err
	}
	return view(actor, saved, true)
}

func holdsAIField(content entity.Content) bool {
	for _, section := range content.Sections {
		for _, item := range section.Content {
			if item.Type == entity.ItemAI {
				return true
			}
		}
	}
	return false
}

// sameAIReading reports whether two versions of a template give the model the same thing to
// read: the same AI fields in the same sections, and around them the same elements,
// conditions and questions, since a field without inputs reads what the report writes.
// Texts and titles are not read. Two versions without an AI field are the same.
func sameAIReading(before, after entity.Content) bool {
	if !holdsAIField(before) && !holdsAIField(after) {
		return true
	}
	type section struct {
		ID       string
		Hidden   bool
		ShowIf   *entity.Condition
		Elements []string
		Fields   []entity.AIField
	}
	type question struct {
		ID       string
		Multiple bool
		OnlyIf   *entity.Condition
		Options  []string
	}
	reading := func(content entity.Content) string {
		sections, questions := []section{}, []question{}
		for _, one := range content.Sections {
			kept := section{ID: one.ID, Hidden: one.Hidden, ShowIf: one.ShowIf}
			for _, item := range one.Content {
				switch {
				case item.Type == entity.ItemElement:
					kept.Elements = append(kept.Elements, item.Element)
				case item.Type == entity.ItemAI && item.AI != nil:
					kept.Fields = append(kept.Fields, *item.AI)
				}
			}
			sections = append(sections, kept)
		}
		for _, one := range content.Questions {
			kept := question{ID: one.ID, Multiple: one.Multiple, OnlyIf: one.OnlyIf}
			for _, option := range one.Options {
				kept.Options = append(kept.Options, option.ID)
			}
			questions = append(questions, kept)
		}
		encoded, _ := json.Marshal([]any{sections, questions})
		return string(encoded)
	}
	return reading(before) == reading(after)
}

// Share shares the user's own template with the workspace, or stops sharing it.
// report_templates.manage may stop the sharing of anybody's, and is needed to share a
// template that holds an AI field: every member who uses it sends its request to the model.
func (service *ReportTemplateService) Share(ctx context.Context, actor Actor, id string, shared bool) (entity.Template, error) {
	row, err := service.ownRow(ctx, actor, id)
	if err != nil && !(err.Error() == apiError.ForbiddenAccess && row.ID != "" && !shared && actor.CanManage) {
		return entity.Template{}, err
	}
	if shared && !actor.CanShare {
		return entity.Template{}, errors.New(apiError.ForbiddenAccess)
	}
	if shared && !row.Shared && !actor.CanManage {
		content, err := entity.DecodeContent(row.Content)
		if err != nil {
			return entity.Template{}, errors.New(apiError.DatabaseError)
		}
		if holdsAIField(content) {
			return entity.Template{}, errors.New(apiError.ReportTemplateAIShare)
		}
	}
	if row.Shared != shared {
		action := medlog.TemplateUnshared
		if shared {
			action = medlog.TemplateShared
		}
		if row, err = service.Repository.SetShared(ctx, actor.TenantID, row, shared, service.audit(actor, action)); err != nil {
			return entity.Template{}, err
		}
	}
	return view(actor, row, row.OwnerID == actor.UserID)
}

// Delete removes the user's own template.
func (service *ReportTemplateService) Delete(ctx context.Context, actor Actor, id string) error {
	row, err := service.ownRow(ctx, actor, id)
	if err != nil {
		return err
	}
	return service.Repository.Delete(ctx, actor.TenantID, actor.UserID, row.ID, service.audit(actor, medlog.TemplateDeleted))
}

// Versions returns the last 20 versions of the user's own template, newest first.
func (service *ReportTemplateService) Versions(ctx context.Context, actor Actor, id string) ([]Version, error) {
	row, err := service.ownRow(ctx, actor, id)
	if err != nil {
		return nil, err
	}
	rows, err := service.Repository.Versions(ctx, actor.TenantID, actor.UserID, row.ID)
	if err != nil {
		return nil, err
	}
	versions := make([]Version, 0, len(rows))
	for _, row := range rows {
		content, err := entity.DecodeContent(row.Content)
		if err != nil {
			return nil, errors.New(apiError.DatabaseError)
		}
		versions = append(versions, Version{Version: row.Version, Name: entity.Text{FR: row.NameFR, EN: row.NameEN}, Content: content, CreatedAt: row.CreatedAt.UTC()})
	}
	return versions, nil
}

// library is the part of the registry's answer read here.
type library struct {
	Models []struct {
		ModelName         string            `json:"modelName"`
		ConfiguredVersion string            `json:"configuredVersion"`
		Origin            string            `json:"origin"`
		Elements          []json.RawMessage `json:"elements"`
	} `json:"models"`
	Concepts []json.RawMessage `json:"concepts"`
	Rules    []json.RawMessage `json:"rules"`
	ids      map[string]bool
	// produced are the elements of a model or a rule: a concept may have its value from another modality.
	produced map[string]bool
}

func decodeLibrary(raw json.RawMessage) (library, error) {
	var registry library
	if err := json.Unmarshal(raw, &registry); err != nil {
		return library{}, errors.New(apiError.ReportElementsUnavailable)
	}
	registry.ids, registry.produced = map[string]bool{}, map[string]bool{}
	see := func(entries []json.RawMessage, produced bool) {
		for _, entry := range entries {
			var named struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(entry, &named) == nil && named.ID != "" {
				registry.ids[named.ID] = true
				registry.produced[named.ID] = registry.produced[named.ID] || produced
			}
		}
	}
	for _, model := range registry.Models {
		see(model.Elements, true)
	}
	see(registry.Concepts, false)
	see(registry.Rules, true)
	return registry, nil
}

func (registry library) has(id string) bool { return registry.ids[id] }

// gives reports whether the value of a source comes from a model or a rule of this registry.
func (registry library) gives(source entity.Source) bool {
	for _, model := range registry.Models {
		if model.ModelName != "" && model.ModelName == source.ModelName {
			return true
		}
	}
	return source.Element != "" && registry.produced[source.Element]
}

// visibleModel returns the check of one model of the registry for the user: the
// one of the stored results. A model that cannot be decided is refused. nil
// accepts every model.
func (service *ReportTemplateService) visibleModel(ctx context.Context, actor Actor) (func(name, version string) bool, error) {
	if actor.AllowModel == nil && actor.AllowModelName == nil {
		return nil, nil
	}
	if actor.AllowModel == nil || actor.AllowModelName == nil || service.Results == nil {
		return nil, errors.New(apiError.AccessUnavailable)
	}
	check, err := service.Results.RecordedModelAccess(ctx, actor.TenantID, actor.AllowModel)
	if err != nil {
		return nil, errors.New(apiError.AccessUnavailable)
	}
	return func(name, version string) bool { return actor.AllowModelName(name) && check(name, version) == nil }, nil
}

// Library returns the element registry without the models the user may not see.
// Measured values are not a model: every role has them, as in the stored results.
func (service *ReportTemplateService) Library(ctx context.Context, actor Actor, modality string) (json.RawMessage, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	visible, err := service.visibleModel(ctx, actor)
	if err != nil {
		return nil, err
	}
	raw, err := service.Elements.Library(ctx, actor.TenantID, modality)
	if err != nil || visible == nil {
		return raw, err
	}
	var whole map[string]json.RawMessage
	var models []json.RawMessage
	registry, err := decodeLibrary(raw)
	if err != nil || json.Unmarshal(raw, &whole) != nil || json.Unmarshal(whole["models"], &models) != nil || len(models) != len(registry.Models) {
		return nil, errors.New(apiError.ReportElementsUnavailable)
	}
	kept := []json.RawMessage{}
	for index, model := range registry.Models {
		if model.Origin == entity.SourceMeasured || visible(model.ModelName, model.ConfiguredVersion) {
			kept = append(kept, models[index])
		}
	}
	if whole["models"], err = json.Marshal(kept); err != nil {
		return nil, errors.New(apiError.ReportElementsUnavailable)
	}
	return json.Marshal(whole)
}

// Resolve returns the values of elements for one study the user may read, from
// the models the user may see.
func (service *ReportTemplateService) Resolve(ctx context.Context, actor Actor, studyInstanceUID string, ids []string) (json.RawMessage, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	studyInstanceUID = strings.TrimSpace(studyInstanceUID)
	if len(studyInstanceUID) > 64 || !dicomUIDPattern.MatchString(studyInstanceUID) || len(ids) == 0 || len(ids) > entity.MaxElements {
		return nil, errors.New(apiError.InvalidPayload)
	}
	if service.Results == nil {
		return nil, errors.New(apiError.AccessUnavailable)
	}
	if err := service.Results.RequireStudyVisible(ctx, actor.TenantID, studyInstanceUID); err != nil {
		return nil, err
	}
	visible, err := service.visibleModel(ctx, actor)
	if err != nil {
		return nil, err
	}
	var models any = "all"
	if visible != nil {
		raw, err := service.Elements.Library(ctx, actor.TenantID, "")
		if err != nil {
			return nil, err
		}
		registry, err := decodeLibrary(raw)
		if err != nil {
			return nil, err
		}
		names := []string{}
		for _, model := range registry.Models {
			if model.Origin != entity.SourceMeasured && visible(model.ModelName, model.ConfiguredVersion) {
				names = append(names, model.ModelName)
			}
		}
		models = names
	}
	raw, err := service.Elements.Resolve(ctx, actor.TenantID, studyInstanceUID, ids, models)
	if err != nil || visible == nil {
		return raw, err
	}
	return withoutRefusedRuns(raw, visible)
}

// withoutRefusedRuns takes out the values read from a run the user may not see: the
// request names models, and the run may be of another version than the configured one.
// A newer run of a version hidden from the user is not told either.
func withoutRefusedRuns(raw json.RawMessage, visible func(name, version string) bool) (json.RawMessage, error) {
	type source struct {
		Origin string `json:"origin"`
		Source *struct {
			ModelName    string `json:"modelName"`
			ModelVersion string `json:"modelVersion"`
			NewerRun     *struct {
				ModelVersion string `json:"modelVersion"`
			} `json:"newerRun"`
		} `json:"source"`
		Reason *struct {
			Code string `json:"code"`
		} `json:"reason"`
	}
	var whole map[string]json.RawMessage
	var elements []map[string]json.RawMessage
	if json.Unmarshal(raw, &whole) != nil || json.Unmarshal(whole["elements"], &elements) != nil {
		return nil, errors.New(apiError.ReportElementsUnavailable)
	}
	for index, element := range elements {
		var from source
		if full, err := json.Marshal(element); err != nil || json.Unmarshal(full, &from) != nil {
			return nil, errors.New(apiError.ReportElementsUnavailable)
		}
		// The other values of a concept carry a source each, without their origin; the sources
		// without a value say why, sometimes with the version of a run.
		delete(element, "alternatives")
		delete(element, "skipped")
		if from.Source == nil && from.Reason != nil && (from.Reason.Code == "version_not_declared" || from.Reason.Code == "not_in_this_version") {
			// A concept has no source to check, and this reason names the version of its run.
			delete(element, "sentence")
			element["reason"] = json.RawMessage(`{"code":"no_source","fr":"aucune source n'a de valeur pour cet examen","en":"no source has a value for this exam"}`)
		}
		if from.Source == nil || from.Origin == entity.SourceMeasured {
			continue
		}
		if visible(from.Source.ModelName, from.Source.ModelVersion) {
			if newer := from.Source.NewerRun; newer != nil && !visible(from.Source.ModelName, newer.ModelVersion) {
				var run map[string]json.RawMessage
				if json.Unmarshal(element["source"], &run) != nil {
					return nil, errors.New(apiError.ReportElementsUnavailable)
				}
				run["newerRun"] = json.RawMessage(`null`)
				encoded, err := json.Marshal(run)
				if err != nil {
					return nil, errors.New(apiError.ReportElementsUnavailable)
				}
				element["source"] = encoded
			}
			continue
		}
		elements[index] = map[string]json.RawMessage{"id": element["id"], "label": element["label"], "concept": element["concept"],
			"state": json.RawMessage(`"not_assessed"`), "origin": json.RawMessage(`null`), "source": json.RawMessage(`null`),
			"reason": json.RawMessage(`{"code":"model_not_available","fr":"cette version du modèle n'est pas accessible à votre rôle","en":"this model version is not available to your role"}`)}
	}
	var err error
	if whole["elements"], err = json.Marshal(elements); err != nil {
		return nil, errors.New(apiError.ReportElementsUnavailable)
	}
	return json.Marshal(whole)
}

// Render fills a template for one study with the user's answers so far. Nothing
// is stored and nothing is written to the exam.
func (service *ReportTemplateService) Render(ctx context.Context, actor Actor, id, studyInstanceUID string, answers map[string]entity.Answer) (entity.Report, error) {
	template, err := service.Get(ctx, actor, id)
	if err != nil {
		return entity.Report{}, err
	}
	template = entity.ForAnswers(template, answers)
	if err := template.Content.CheckAnswers(answers); err != nil {
		return entity.Report{}, err
	}
	facts, err := service.factsOf(ctx, actor, template, studyInstanceUID)
	if err != nil {
		return entity.Report{}, err
	}
	report := template.Content.Render(facts, answers)
	report.Template = entity.ReportTemplateRef{ID: template.ID, Name: template.Name.Filled(), DotPhrase: template.DotPhrase, Version: template.Version}
	report.StudyInstanceUID, report.RenderedAt = strings.TrimSpace(studyInstanceUID), service.now().UTC()
	provisional, _, err := service.provisionalRuns(ctx, actor, template, studyInstanceUID, facts)
	if err != nil {
		return entity.Report{}, err
	}
	// What a text of each AI field is written from in this report: the request to write
	// it names it, and a text written from another basis is out of date.
	for _, section := range report.Sections {
		for index := range section.Sentences {
			if sentence := &section.Sentences[index]; sentence.State == entity.SentenceAIField {
				_, _, _, sentence.AIBasis, _ = aiFieldOf(template, studyInstanceUID, sentence.AIField, facts, provisional, answers)
			}
		}
	}
	return report, nil
}

// factsOf reads from study-service every element the template names, for one exam the
// user may read, from the models the user may see.
func (service *ReportTemplateService) factsOf(ctx context.Context, actor Actor, template entity.Template, studyInstanceUID string) ([]entity.Fact, error) {
	facts := []entity.Fact{}
	if ids := template.Content.ElementIDs(); len(ids) > 0 {
		raw, err := service.Resolve(ctx, actor, studyInstanceUID, ids)
		if err != nil {
			return nil, err
		}
		var resolved struct {
			StudyInstanceUID string        `json:"studyInstanceUID"`
			Elements         []entity.Fact `json:"elements"`
		}
		if err := json.Unmarshal(raw, &resolved); err != nil || resolved.StudyInstanceUID != strings.TrimSpace(studyInstanceUID) {
			// Another study's values must never fill this report.
			return nil, errors.New(apiError.ReportElementsUnavailable)
		}
		facts = resolved.Elements
	} else if service.Results == nil {
		return nil, errors.New(apiError.AccessUnavailable)
	} else if err := service.Results.RequireStudyVisible(ctx, actor.TenantID, studyInstanceUID); err != nil {
		return nil, err
	}
	return facts, nil
}
