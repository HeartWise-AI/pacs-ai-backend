package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"golang.org/x/text/unicode/norm"

	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/reporttemplate/domain/entity"
)

// States of an AI field after a request to write it.
const (
	AIFieldWritten = "written"
	// AIFieldRefused: what the model answered broke a rule of the contract, or the
	// model had no fact to answer with. The field stays empty.
	AIFieldRefused = "refused"
	// AIFieldMissingInputs: no result of the exam for any element the field reads.
	AIFieldMissingInputs = "missing_inputs"
	// AIFieldUnavailable: the chat model gave no answer, or the use could not be logged.
	AIFieldUnavailable = "unavailable"
	// AIFieldLimited: too many requests of this user or of this workspace.
	AIFieldLimited = "limited"
	// AIFieldOutOfDate: the report the request was made from is no longer the report of
	// this exam (another run, another result, another version of the template, another
	// answer). The model is not asked: the report is rendered again first.
	AIFieldOutOfDate = "out_of_date"
)

// MaxAIFieldsInFlight is how many AI fields one user of one workspace may have the
// model writing at a time through this process. The chat backend has its own limits
// per user and per workspace (rate, calls in flight, calls a day).
const MaxAIFieldsInFlight = 2

// FieldFact is one fact of the exam as the chat model reads it: a number to name it
// by, and the line a report element rendered, whole, in one language. No value, no
// unit, no identifier of the exam, of a run or of a person.
type FieldFact struct {
	ID     string `json:"id"`
	Phrase string `json:"phrase"`
	// Required: a field that leaves this fact out is refused.
	Required bool `json:"required,omitempty"`
}

// FieldRequest is everything the chat model receives for one AI field: the request
// its author stored and the facts.
type FieldRequest struct {
	Language string      `json:"language"`
	Request  string      `json:"request"`
	Facts    []FieldFact `json:"facts"`
}

// FieldCaller is who the request is made for: the chat backend counts its limits by
// user and by workspace. Neither is sent to the model.
type FieldCaller struct {
	TenantID string
	UserID   string
}

// FieldAnswer is what the chat backend answers. Sentences is set only when Status is
// written: the structure the model answered, which api-pacs checks again and writes the
// text from. Text is what the chat backend wrote from it: it must be the same.
type FieldAnswer struct {
	Status        string            `json:"status"` // written, refused, unavailable, limited
	Text          string            `json:"text"`
	Facts         []string          `json:"facts"`
	Sentences     [][]entity.AIPart `json:"sentences"`
	Reason        string            `json:"reason"`
	Detail        []string          `json:"detail"`
	PromptVersion string            `json:"promptVersion"`
	Model         string            `json:"model"`
	InputTokens   int               `json:"inputTokens"`
	OutputTokens  int               `json:"outputTokens"`
}

// FieldWriter asks the chat model to assemble one field.
type FieldWriter interface {
	Write(ctx context.Context, caller FieldCaller, request FieldRequest) (FieldAnswer, error)
}

// ChatFieldWriter calls the chat backend (cardio-agent medical-agent, TEMPLATE_AI_FIELDS
// there) with the client of the chat: the shared service token, the user and the
// workspace api-pacs acts for, no user token.
type ChatFieldWriter struct {
	BaseURL string
	Client  *http.Client
}

const (
	fieldAnswerMaxBytes = 64 << 10
	fieldMaxTokens      = 10_000_000
)

// A rules version, a reason and a model name are codes. Anything else in their place is
// not an answer of the chat backend.
var fieldCode = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,79}$`)

// Write posts the request. Any failure is one error: the caller shows the field as
// unavailable. A refusal, a limit and a model that did not answer are answers.
func (writer *ChatFieldWriter) Write(ctx context.Context, caller FieldCaller, request FieldRequest) (FieldAnswer, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(writer.BaseURL), "/")
	if baseURL == "" || writer.Client == nil {
		return FieldAnswer{}, errors.New("no chat backend")
	}
	if strings.TrimSpace(caller.TenantID) == "" || strings.TrimSpace(caller.UserID) == "" {
		return FieldAnswer{}, errors.New("no caller")
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		return FieldAnswer{}, err
	}
	call, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/template-ai-fields/generate", bytes.NewReader(encoded))
	if err != nil {
		return FieldAnswer{}, errors.New("invalid request")
	}
	call.Header.Set("Content-Type", "application/json")
	call.Header.Set("X-Pacs-User-Id", caller.UserID)
	call.Header.Set("X-Pacs-Tenant-Id", caller.TenantID)
	response, err := writer.Client.Do(call)
	if err != nil {
		return FieldAnswer{}, errors.New("chat backend unreachable")
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, fieldAnswerMaxBytes+1))
	if err != nil || len(raw) > fieldAnswerMaxBytes {
		return FieldAnswer{}, errors.New("unreadable answer")
	}
	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusTooManyRequests, http.StatusUnprocessableEntity:
		// {"detail": {"error": "limited", "code": "user_rate"}} or {"detail": {"error": "identifier"}}
		var problem struct {
			Detail struct {
				Error string `json:"error"`
				Code  string `json:"code"`
			} `json:"detail"`
		}
		_ = json.Unmarshal(raw, &problem)
		switch {
		case response.StatusCode == http.StatusTooManyRequests && fieldCode.MatchString(problem.Detail.Code):
			return FieldAnswer{Status: AIFieldLimited, Reason: problem.Detail.Code}, nil
		case response.StatusCode == http.StatusUnprocessableEntity && problem.Detail.Error == "identifier":
			return FieldAnswer{Status: AIFieldRefused, Reason: "identifier"}, nil
		}
		return FieldAnswer{}, fmt.Errorf("status %d", response.StatusCode)
	default:
		return FieldAnswer{}, fmt.Errorf("status %d", response.StatusCode)
	}
	var answer FieldAnswer
	if json.Unmarshal(raw, &answer) != nil {
		return FieldAnswer{}, errors.New("unreadable answer")
	}
	switch answer.Status {
	case AIFieldWritten:
		if strings.TrimSpace(answer.Text) == "" || len(answer.Facts) == 0 || len(answer.Sentences) == 0 || answer.Reason != "" {
			return FieldAnswer{}, errors.New("unreadable answer")
		}
	case AIFieldRefused, AIFieldUnavailable:
		if !fieldCode.MatchString(answer.Reason) {
			return FieldAnswer{}, errors.New("unreadable answer")
		}
		answer.Text, answer.Facts, answer.Sentences = "", nil, nil
	default:
		return FieldAnswer{}, errors.New("unknown status")
	}
	if (answer.PromptVersion != "" && !fieldCode.MatchString(answer.PromptVersion)) || (answer.Model != "" && !fieldCode.MatchString(answer.Model)) ||
		answer.InputTokens < 0 || answer.InputTokens > fieldMaxTokens || answer.OutputTokens < 0 || answer.OutputTokens > fieldMaxTokens {
		return FieldAnswer{}, errors.New("unreadable answer")
	}
	return answer, nil
}

// AIFieldResult is the answer of the generate route. Text is empty unless State is written.
type AIFieldResult struct {
	Field    string `json:"field"`
	Language string `json:"language"`
	State    string `json:"state"`
	Text     string `json:"text"`
	// Reason says, in a few words, why the field is empty.
	Reason *entity.Text `json:"reason,omitempty"`
	// Basis names what the text is written from (entity.AIBasis); TemplateVersion is the
	// version of the template that was read.
	Basis           string `json:"basis"`
	TemplateVersion int    `json:"templateVersion"`
	// Missing are the results the field reads that this exam does not have.
	Missing []entity.Omitted `json:"missing"`
	// NotIncluded are the results the model read and left out of the text.
	NotIncluded []entity.Omitted `json:"notIncluded"`
	// Sources are the runs and rules of the facts in the text.
	Sources []entity.Source `json:"sources"`
	// Cautions are those of the facts in the text, each once; Predicted says that one
	// of them is a prediction of a measurement. Both are shown with the text.
	Cautions  []entity.Text `json:"cautions"`
	Predicted bool          `json:"predicted,omitempty"`
}

// Why a field is empty, by the code of the chat backend. One sentence each.
var aiRefusalReasons = map[string]entity.Text{
	"no_answer":               {FR: "Aucun résultat de cet examen ne répond à ce que ce champ demande.", EN: "No result of this exam answers what this field asks for."},
	"free_text_not_allowed":   {FR: "Texte refusé : texte libre non autorisé.", EN: "Text refused: free text is not allowed."},
	"unknown_fact":            {FR: "Texte refusé : il citait un résultat qui n'existe pas.", EN: "Text refused: it quoted a result that does not exist."},
	"fact_repeated":           {FR: "Texte refusé : un résultat y figurait deux fois.", EN: "Text refused: a result was in it twice."},
	"facts_not_separated":     {FR: "Texte refusé : deux résultats se suivaient sans mot de liaison.", EN: "Text refused: two results followed each other without a linking word."},
	"sentence_without_fact":   {FR: "Texte refusé : une phrase ne contenait aucun résultat.", EN: "Text refused: a sentence held no result."},
	"text_after_last_fact":    {FR: "Texte refusé : une phrase ne se terminait pas par un résultat.", EN: "Text refused: a sentence did not end with a result."},
	"text_not_allowed_here":   {FR: "Texte refusé : un mot de liaison n'était pas à sa place.", EN: "Text refused: a linking word was not in its place."},
	"negative_fact_not_alone": {FR: "Texte refusé : un résultat négatif n'était pas seul dans sa phrase.", EN: "Text refused: a negative result was not alone in its sentence."},
	"required_fact_missing":   {FR: "Texte refusé : un résultat que ce champ doit contenir manquait.", EN: "Text refused: a result this field must hold was missing."},
	"too_long":                {FR: "Texte refusé : trop long.", EN: "Text refused: too long."},
	"empty":                   {FR: "Le modèle n'a rien répondu.", EN: "The model answered nothing."},
	"malformed_output":        {FR: "Texte refusé : la réponse du modèle n'avait pas la forme attendue.", EN: "Text refused: the model's answer did not have the expected form."},
	"truncated":               {FR: "Texte refusé : la réponse du modèle était coupée.", EN: "Text refused: the model's answer was cut off."},
	"model_refusal":           {FR: "Le modèle a refusé de répondre.", EN: "The model declined to answer."},
	"identifier":              {FR: "Demande refusée : un texte contenait un identifiant.", EN: "Request refused: a text held an identifier."},
}

var aiUnavailableReasons = map[string]entity.Text{
	"timeout":        {FR: "Le modèle n'a pas répondu à temps. Réessayez, ou écrivez le champ.", EN: "The model did not answer in time. Try again, or write the field."},
	"not_configured": {FR: "Rédaction par IA non configurée sur ce serveur.", EN: "AI writing is not set up on this server."},
}

var (
	aiRefusedOther     = entity.Text{FR: "Texte refusé.", EN: "Text refused."}
	aiUnavailableOther = entity.Text{FR: "Rédaction par IA indisponible. Réessayez, ou écrivez le champ.", EN: "AI writing is unavailable. Try again, or write the field."}
	aiMissingInputs    = entity.Text{FR: "Aucun résultat de cet examen pour ce champ.", EN: "No result of this exam for this field."}
	aiOutOfDate        = entity.Text{FR: "Le rapport a changé depuis son affichage. Actualisez le rapport, puis générez ce champ.", EN: "The report has changed since it was displayed. Refresh the report, then generate this field."}
	aiNotInReport      = entity.Text{FR: "section absente de ce rapport", EN: "section not in this report"}
	aiPhraseTooLong    = entity.Text{FR: "résultat trop long pour un champ IA", EN: "result too long for an AI field"}
	aiPhraseUnreadable = entity.Text{FR: "résultat illisible pour un champ IA", EN: "result an AI field cannot read"}
	// The resolver of study-service reads the diagnostic phase of an angiogram.
	aiDiagnosticPhase = entity.Text{FR: "Résultats de la phase diagnostique seulement, sans ceux d'après l'angioplastie.", EN: "Results of the diagnostic phase only, without those after angioplasty."}
	aiLimitedUser     = entity.Text{FR: "Trop de champs IA demandés à la fois. Réessayez dans un instant.", EN: "Too many AI fields asked for at once. Try again in a moment."}
	aiLimitedDaily    = entity.Text{FR: "Le nombre de champs IA de la journée est atteint pour cet espace de travail.", EN: "This workspace has reached its number of AI fields for the day."}
)

func aiFieldReason(state, code string) *entity.Text {
	var reason entity.Text
	switch state {
	case AIFieldMissingInputs:
		reason = aiMissingInputs
	case AIFieldOutOfDate:
		reason = aiOutOfDate
	case AIFieldLimited:
		if reason = aiLimitedUser; code == "workspace_daily" {
			reason = aiLimitedDaily
		}
	case AIFieldRefused:
		known, ok := aiRefusalReasons[code]
		if !ok {
			known = aiRefusedOther
		}
		reason = known
	default:
		known, ok := aiUnavailableReasons[code]
		if !ok {
			known = aiUnavailableOther
		}
		reason = known
	}
	return &reason
}

func inOneLanguage(text entity.Text, language string) string {
	text = text.Filled()
	if language == "en" {
		return text.EN
	}
	return text.FR
}

// holdField counts the AI fields each user has the model writing through this service.
func (service *ReportTemplateService) holdField(actor Actor) (release func(), ok bool) {
	key := actor.TenantID + "\x00" + actor.UserID
	service.fieldsMu.Lock()
	defer service.fieldsMu.Unlock()
	if service.fieldsInFlight == nil {
		service.fieldsInFlight = map[string]int{}
	}
	if service.fieldsInFlight[key] >= MaxAIFieldsInFlight {
		return nil, false
	}
	service.fieldsInFlight[key]++
	return func() {
		service.fieldsMu.Lock()
		defer service.fieldsMu.Unlock()
		if service.fieldsInFlight[key]--; service.fieldsInFlight[key] <= 0 {
			delete(service.fieldsInFlight, key)
		}
	}, true
}

// write asks the chat backend while the user holds one of their places. The place is
// given back whatever happens, also when the writer panics.
func (service *ReportTemplateService) write(ctx context.Context, actor Actor, request FieldRequest) (answer FieldAnswer, limited bool, err error) {
	release, free := service.holdField(actor)
	if !free {
		return FieldAnswer{}, true, nil
	}
	defer release()
	answer, err = service.Fields.Write(ctx, FieldCaller{TenantID: actor.TenantID, UserID: actor.UserID}, request)
	return answer, false, err
}

// AIFieldAsk is what the viewer sends to have one AI field written.
type AIFieldAsk struct {
	StudyInstanceUID string
	Language         string
	// Basis is the aiBasis of the sentence in the report the user is looking at.
	Basis string
	// Answers are the answers of that report: they decide which sections it holds.
	Answers map[string]entity.Answer
}

// asks reports whether the request is for the report of this basis.
func (ask AIFieldAsk) asks(basis string, pinned bool) bool { return !pinned || ask.Basis == basis }

// aiFieldOf reads, for one report, the field, the facts it reads and the basis a text of
// it is written from. Render and GenerateAIField both use it: the basis of the sentence
// in the report is the basis the request is checked against.
func aiFieldOf(template entity.Template, studyInstanceUID, fieldID string, facts []entity.Fact, answers map[string]entity.Answer) (field entity.AIField, read []entity.AIFact, missing []entity.Omitted, basis string, found bool) {
	field, ids, skipped, found := template.Content.AIField(fieldID, facts, answers)
	if !found {
		return entity.AIField{}, nil, nil, "", false
	}
	read, missing = entity.AIFacts(ids, facts)
	labels := map[string]entity.Text{}
	for _, fact := range facts {
		if fact.Label != nil {
			labels[fact.ID] = fact.Label.Filled()
		}
	}
	for _, id := range skipped {
		label, named := labels[id]
		if !named {
			label = entity.Text{FR: id, EN: id}
		}
		missing = append(missing, entity.Omitted{Element: id, Label: label, Reason: aiNotInReport})
	}
	return field, read, missing, entity.AIBasis(template.ID, studyInstanceUID, template.Version, field, read, missing), true
}

// GenerateAIField asks the chat model to assemble one AI field of a template, for one
// exam the user may read and for the report the user is looking at. The facts are the
// lines the report elements render for that exam, for the elements the field reads in
// the sections that report holds, from the models the user may see, in one language.
// The request names the basis of the report it was made from: when the exam, a run or
// the template has changed since, the model is not asked and the state is out_of_date.
// The model receives the facts and the request stored in the template, nothing else; it
// answers which facts to use and with which linking words. That structure is checked
// here with the lists and the rules of the chat backend, and the text is written here
// from the facts that were sent: nothing the chat backend wrote is shown. A field with
// inputs must hold every one of them that has a result. Every use is logged in MedLog
// without any text, also when the user's request has ended meanwhile; a use that cannot
// be logged returns no text.
func (service *ReportTemplateService) GenerateAIField(ctx context.Context, actor Actor, id, fieldID string, ask AIFieldAsk) (AIFieldResult, error) {
	return service.generateAIField(ctx, actor, id, fieldID, ask, true)
}

func (service *ReportTemplateService) generateAIField(ctx context.Context, actor Actor, id, fieldID string, ask AIFieldAsk, pinned bool) (AIFieldResult, error) {
	if !entity.AIFieldsEnabled() {
		return AIFieldResult{}, errors.New(apiError.MissingRecord)
	}
	// Who asks is checked before what is asked.
	template, err := service.Get(ctx, actor, id)
	if err != nil {
		return AIFieldResult{}, err
	}
	language := ask.Language
	if language != "fr" && language != "en" {
		return AIFieldResult{}, errors.New(apiError.InvalidPayload)
	}
	if err := template.Content.CheckAnswers(ask.Answers); err != nil {
		return AIFieldResult{}, err
	}
	studyInstanceUID := strings.TrimSpace(ask.StudyInstanceUID)
	if len(studyInstanceUID) > 64 || !dicomUIDPattern.MatchString(studyInstanceUID) {
		return AIFieldResult{}, errors.New(apiError.InvalidPayload)
	}
	// The facts of the report, read as Render reads them.
	resolved, err := service.factsOf(ctx, actor, template, studyInstanceUID)
	if err != nil {
		return AIFieldResult{}, err
	}
	field, facts, missing, basis, found := aiFieldOf(template, studyInstanceUID, fieldID, resolved, ask.Answers)
	if !found {
		return AIFieldResult{}, errors.New(apiError.MissingRecord)
	}
	if len(facts)+len(missing) > entity.MaxAIInputs {
		// A template stored before the limit covered a field without inputs.
		return AIFieldResult{}, errors.New(apiError.InvalidPayload)
	}
	result := AIFieldResult{Field: field.ID, Language: language, Basis: basis, TemplateVersion: template.Version, Missing: missing,
		NotIncluded: []entity.Omitted{}, Sources: []entity.Source{}, Cautions: []entity.Text{}}
	request := FieldRequest{Language: language, Request: field.Prompt, Facts: []FieldFact{}}
	sent, phrases, required := map[string]entity.AIFact{}, map[string]string{}, []string{}
	for _, fact := range facts {
		// One writing of an accent, as the chat backend compares words.
		phrase := norm.NFC.String(inOneLanguage(fact.Phrase, language))
		var why *entity.Text
		switch {
		case entity.AIPhrase(phrase) == "" || entity.AIUnprinted(phrase):
			why = &aiPhraseUnreadable
		case utf8.RuneCountInString(phrase) > entity.MaxAIPhraseLength:
			why = &aiPhraseTooLong
		}
		if why != nil {
			result.Missing = append(result.Missing, entity.Omitted{Element: fact.Element, Label: fact.Label, Reason: *why})
			continue
		}
		number := "F" + strconv.Itoa(len(request.Facts)+1)
		// A field that names its inputs states each of them: the model orders and links
		// them, it cannot leave one out. A field that reads the whole report chooses.
		must := len(field.Inputs) > 0
		request.Facts = append(request.Facts, FieldFact{ID: number, Phrase: phrase, Required: must})
		sent[number], phrases[number] = fact, phrase
		if must {
			required = append(required, number)
		}
	}
	answer := FieldAnswer{}
	var angiogram library
	if len(request.Facts) > 0 && ask.asks(basis, pinned) {
		// Read before the model is asked: a text that cannot say which phase it reads is not written.
		raw, err := service.Elements.Library(ctx, actor.TenantID, "angiogram")
		if err != nil {
			return AIFieldResult{}, err
		}
		if angiogram, err = decodeLibrary(raw); err != nil {
			return AIFieldResult{}, err
		}
	}
	switch {
	case !ask.asks(basis, pinned):
		result.State = AIFieldOutOfDate
	case len(request.Facts) == 0:
		result.State = AIFieldMissingInputs
	case entity.AIPromptRefused(field.Prompt):
		// Stored before the check of today, or in the database by hand: it is not sent.
		result.State, answer.Reason = AIFieldRefused, "identifier"
	case service.Audit == nil:
		// A use that cannot be logged is not made.
		result.State, answer.Reason = AIFieldUnavailable, "audit_unavailable"
	case service.Fields == nil:
		result.State, answer.Reason = AIFieldUnavailable, "not_configured"
	default:
		var limited bool
		answer, limited, err = service.write(ctx, actor, request)
		switch {
		case limited:
			result.State, answer.Reason = AIFieldLimited, "user_concurrency"
		case err != nil:
			log.Printf("[report templates] AI field: chat backend: %v", err)
			answer = FieldAnswer{Reason: "chat_backend"}
			if ctx.Err() != nil {
				answer.Reason = "request_ended"
			}
			result.State = AIFieldUnavailable
		case answer.Status == AIFieldWritten:
			text, used, broken := entity.ComposeAIField(answer.Sentences, phrases, language, required)
			if broken == "" && text != answer.Text {
				// The two writers of the same structure disagree: the lists or the rules differ.
				broken = "text_differs"
			}
			if broken != "" {
				log.Printf("[report templates] AI field: the answer of the chat backend breaks a rule here: %s", broken)
				result.State, answer.Reason, answer.Facts = AIFieldUnavailable, "text_not_from_facts", nil
				break
			}
			result.State, result.Text, answer.Facts = AIFieldWritten, text, used
			seen, inText := map[entity.Text]bool{}, map[string]bool{}
			for _, number := range used {
				fact := sent[number]
				inText[number] = true
				result.Sources = append(result.Sources, fact.Source)
				result.Predicted = result.Predicted || fact.Predicted
				for _, caution := range fact.Cautions {
					if !seen[caution] {
						seen[caution] = true
						result.Cautions = append(result.Cautions, caution)
					}
				}
			}
			for _, number := range used {
				if angiogram.gives(sent[number].Source) {
					result.Cautions = append(result.Cautions, aiDiagnosticPhase)
					break
				}
			}
			for _, fact := range request.Facts {
				if !inText[fact.ID] {
					result.NotIncluded = append(result.NotIncluded, entity.Omitted{Element: sent[fact.ID].Element, Label: sent[fact.ID].Label,
						Reason: entity.Text{FR: "lu par le modèle, absent du texte", EN: "read by the model, not in the text"}})
				}
			}
		default:
			result.State = answer.Status
		}
	}
	if result.State != AIFieldWritten {
		result.Reason = aiFieldReason(result.State, answer.Reason)
	}
	if result.State == AIFieldOutOfDate {
		// Nothing was read by the model and nothing is shown: there is no use to log.
		return result, nil
	}
	if err := service.logAIField(ctx, actor, template, result, answer, len(request.Facts)); err != nil {
		// Not logged: not shown.
		result.State, result.Text, result.Reason = AIFieldUnavailable, "", aiFieldReason(AIFieldUnavailable, "")
		result.Sources, result.Cautions, result.NotIncluded, result.Predicted = []entity.Source{}, []entity.Text{}, []entity.Omitted{}, false
	}
	return result, nil
}

func (service *ReportTemplateService) logAIField(ctx context.Context, actor Actor, template entity.Template, result AIFieldResult, answer FieldAnswer, inputs int) error {
	if service.Audit == nil {
		return errors.New(apiError.ReportTemplateAuditUnavailable)
	}
	// The model may have been called: the use is logged even when the request of the
	// user has ended meanwhile.
	logCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	used := 0
	if result.State == AIFieldWritten {
		used = len(answer.Facts)
	}
	err := service.Repository.LogUse(logCtx, template.ID, template.Version,
		func(ctx context.Context, exec sqlx.ExecerContext, id string, version int) error {
			return service.Audit.LogReportTemplateIn(ctx, exec, actor.TenantID, medlog.ReportTemplateEvent{
				UserID: actor.UserID, TemplateID: id, Action: medlog.TemplateAIField, Version: version,
				AIFieldOutcome: result.State, AIFieldReason: answer.Reason, AIFieldInputs: inputs, AIFieldUsed: used,
				AIFieldLanguage: result.Language, AIFieldRules: answer.PromptVersion, AIFieldModel: answer.Model,
				AIFieldTokensIn: answer.InputTokens, AIFieldTokensOut: answer.OutputTokens,
			}, service.now())
		})
	if err != nil {
		log.Printf("[report templates] AI field of %s not shown: cannot log it in MedLog: %v", template.ID, err)
	}
	return err
}
