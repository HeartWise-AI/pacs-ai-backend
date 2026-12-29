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
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"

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

// FieldAnswer is what the chat backend answers. Text is set only when Status is
// written; it is made of the phrases of Facts, verbatim, and of linking words.
type FieldAnswer struct {
	Status        string   `json:"status"` // written, refused, unavailable, limited
	Text          string   `json:"text"`
	Facts         []string `json:"facts"`
	Reason        string   `json:"reason"`
	Detail        []string `json:"detail"`
	PromptVersion string   `json:"promptVersion"`
	Model         string   `json:"model"`
	InputTokens   int      `json:"inputTokens"`
	OutputTokens  int      `json:"outputTokens"`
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
		if strings.TrimSpace(answer.Text) == "" || len(answer.Facts) == 0 || answer.Reason != "" {
			return FieldAnswer{}, errors.New("unreadable answer")
		}
	case AIFieldRefused, AIFieldUnavailable:
		if !fieldCode.MatchString(answer.Reason) {
			return FieldAnswer{}, errors.New("unreadable answer")
		}
		answer.Text, answer.Facts = "", nil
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
	// Missing are the results the field reads that this exam does not have.
	Missing []entity.Omitted `json:"missing"`
	// Sources are the runs and rules of the facts in the text.
	Sources []entity.Source `json:"sources"`
	// Cautions are those of the facts in the text, each once; Predicted says that one
	// of them is a prediction of a measurement. Both are shown with the text.
	Cautions  []entity.Text `json:"cautions"`
	Predicted bool          `json:"predicted,omitempty"`
}

// Why a field is empty, by the code of the chat backend. One sentence each.
var aiRefusalReasons = map[string]entity.Text{
	"no_answer":             {FR: "Aucun résultat de cet examen ne répond à ce que ce champ demande.", EN: "No result of this exam answers what this field asks for."},
	"free_text_not_allowed": {FR: "Texte refusé : texte libre non autorisé.", EN: "Text refused: free text is not allowed."},
	"unknown_fact":          {FR: "Texte refusé : il citait un résultat qui n'existe pas.", EN: "Text refused: it quoted a result that does not exist."},
	"fact_repeated":         {FR: "Texte refusé : un résultat y figurait deux fois.", EN: "Text refused: a result was in it twice."},
	"facts_not_separated":   {FR: "Texte refusé : deux résultats se suivaient sans mot de liaison.", EN: "Text refused: two results followed each other without a linking word."},
	"sentence_without_fact": {FR: "Texte refusé : une phrase ne contenait aucun résultat.", EN: "Text refused: a sentence held no result."},
	"text_after_last_fact":  {FR: "Texte refusé : une phrase ne se terminait pas par un résultat.", EN: "Text refused: a sentence did not end with a result."},
	"too_long":              {FR: "Texte refusé : trop long.", EN: "Text refused: too long."},
	"empty":                 {FR: "Le modèle n'a rien répondu.", EN: "The model answered nothing."},
	"malformed_output":      {FR: "Texte refusé : la réponse du modèle n'avait pas la forme attendue.", EN: "Text refused: the model's answer did not have the expected form."},
	"truncated":             {FR: "Texte refusé : la réponse du modèle était coupée.", EN: "Text refused: the model's answer was cut off."},
	"model_refusal":         {FR: "Le modèle a refusé de répondre.", EN: "The model declined to answer."},
	"identifier":            {FR: "Demande refusée : un texte contenait un identifiant.", EN: "Request refused: a text held an identifier."},
}

var aiUnavailableReasons = map[string]entity.Text{
	"timeout":        {FR: "Le modèle n'a pas répondu à temps. Réessayez, ou écrivez le champ.", EN: "The model did not answer in time. Try again, or write the field."},
	"not_configured": {FR: "Rédaction par IA non configurée sur ce serveur.", EN: "AI writing is not set up on this server."},
}

var (
	aiRefusedOther     = entity.Text{FR: "Texte refusé.", EN: "Text refused."}
	aiUnavailableOther = entity.Text{FR: "Rédaction par IA indisponible. Réessayez, ou écrivez le champ.", EN: "AI writing is unavailable. Try again, or write the field."}
	aiMissingInputs    = entity.Text{FR: "Aucun résultat de cet examen pour ce champ.", EN: "No result of this exam for this field."}
	aiLimitedUser      = entity.Text{FR: "Trop de champs IA demandés à la fois. Réessayez dans un instant.", EN: "Too many AI fields asked for at once. Try again in a moment."}
	aiLimitedDaily     = entity.Text{FR: "Le nombre de champs IA de la journée est atteint pour cet espace de travail.", EN: "This workspace has reached its number of AI fields for the day."}
)

// refusedWords are the words the model wrote that are not linking words, as the chat
// backend names them: letters only, short, at most three. Shown to the user beside the
// reason, never logged, never part of the report.
func refusedWords(detail []string) string {
	words := []string{}
	for _, piece := range detail {
		piece = strings.TrimSpace(piece)
		if piece == "" || utf8.RuneCountInString(piece) > 24 || len(words) == 3 {
			continue
		}
		plain := true
		for _, r := range piece {
			plain = plain && (unicode.IsLetter(r) || r == '\'' || r == ' ')
		}
		if plain {
			words = append(words, "« "+piece+" »")
		}
	}
	return strings.Join(words, ", ")
}

func aiFieldReason(state, code string, detail []string) *entity.Text {
	var reason entity.Text
	switch state {
	case AIFieldMissingInputs:
		reason = aiMissingInputs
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
		if words := refusedWords(detail); code == "free_text_not_allowed" && words != "" {
			reason = entity.Text{FR: "Texte refusé : texte libre non autorisé : " + words + ".", EN: "Text refused: free text is not allowed: " + words + "."}
		}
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

// asFact is a fact as the chat backend puts it in a sentence: on one line, without
// its final full stop.
func asFact(phrase string) string {
	return strings.TrimRight(strings.Join(strings.Fields(phrase), " "), ". ")
}

// fieldsInFlight counts the AI fields each user has the model writing.
var fieldsInFlight = struct {
	sync.Mutex
	count map[string]int
}{count: map[string]int{}}

func holdField(actor Actor) (release func(), ok bool) {
	key := actor.TenantID + "\x00" + actor.UserID
	fieldsInFlight.Lock()
	defer fieldsInFlight.Unlock()
	if fieldsInFlight.count[key] >= MaxAIFieldsInFlight {
		return nil, false
	}
	fieldsInFlight.count[key]++
	return func() {
		fieldsInFlight.Lock()
		defer fieldsInFlight.Unlock()
		if fieldsInFlight.count[key]--; fieldsInFlight.count[key] <= 0 {
			delete(fieldsInFlight.count, key)
		}
	}, true
}

// GenerateAIField asks the chat model to assemble one AI field of a template, for one
// exam the user may read. The facts are the lines the report elements render for that
// exam, for the elements the field reads, from the models the user may see, in one
// language. The model receives them and the request stored in the template, nothing
// else; it answers which facts to use and with which linking words, and the chat
// backend writes the text from the facts. The text is checked again here: every fact it
// names is one that was sent, and stands in the text word for word. Every use is logged
// in MedLog without any text, also when the user's request has ended meanwhile; a use
// that cannot be logged returns no text.
func (service *ReportTemplateService) GenerateAIField(ctx context.Context, actor Actor, id, fieldID, studyInstanceUID, language string) (AIFieldResult, error) {
	if !entity.AIFieldsEnabled() {
		return AIFieldResult{}, errors.New(apiError.MissingRecord)
	}
	// Who asks is checked before what is asked.
	template, err := service.Get(ctx, actor, id)
	if err != nil {
		return AIFieldResult{}, err
	}
	if language != "fr" && language != "en" {
		return AIFieldResult{}, errors.New(apiError.InvalidPayload)
	}
	field, ids, found := template.Content.AIField(fieldID)
	if !found {
		return AIFieldResult{}, errors.New(apiError.MissingRecord)
	}
	if len(ids) > entity.MaxAIInputs {
		// A template stored before the limit covered a field without inputs.
		return AIFieldResult{}, errors.New(apiError.InvalidPayload)
	}
	result := AIFieldResult{Field: field.ID, Language: language, Missing: []entity.Omitted{}, Sources: []entity.Source{}, Cautions: []entity.Text{}}
	studyInstanceUID = strings.TrimSpace(studyInstanceUID)
	facts := []entity.AIFact{}
	if len(ids) == 0 {
		// Still only for an exam the user may read.
		if len(studyInstanceUID) > 64 || !dicomUIDPattern.MatchString(studyInstanceUID) {
			return AIFieldResult{}, errors.New(apiError.InvalidPayload)
		}
		if service.Results == nil {
			return AIFieldResult{}, errors.New(apiError.AccessUnavailable)
		}
		if err := service.Results.RequireStudyVisible(ctx, actor.TenantID, studyInstanceUID); err != nil {
			return AIFieldResult{}, err
		}
	} else {
		raw, err := service.Resolve(ctx, actor, studyInstanceUID, ids)
		if err != nil {
			return AIFieldResult{}, err
		}
		var resolved struct {
			StudyInstanceUID string        `json:"studyInstanceUID"`
			Elements         []entity.Fact `json:"elements"`
		}
		if err := json.Unmarshal(raw, &resolved); err != nil || resolved.StudyInstanceUID != studyInstanceUID {
			// Another study's values must never reach the model.
			return AIFieldResult{}, errors.New(apiError.ReportElementsUnavailable)
		}
		// In the order of the field; an element that was not asked for is never read.
		facts, result.Missing = entity.AIFacts(ids, resolved.Elements)
	}
	request := FieldRequest{Language: language, Request: field.Prompt, Facts: []FieldFact{}}
	sent := map[string]entity.AIFact{}
	for _, fact := range facts {
		phrase := inOneLanguage(fact.Phrase, language)
		if phrase == "" || utf8.RuneCountInString(phrase) > entity.MaxAIPhraseLength {
			label := entity.Text{FR: fact.Element, EN: fact.Element}
			result.Missing = append(result.Missing, entity.Omitted{Element: fact.Element, Label: label,
				Reason: entity.Text{FR: "résultat trop long pour un champ IA", EN: "result too long for an AI field"}})
			continue
		}
		number := "F" + strconv.Itoa(len(request.Facts)+1)
		request.Facts = append(request.Facts, FieldFact{ID: number, Phrase: phrase})
		sent[number] = fact
	}
	answer := FieldAnswer{}
	switch {
	case len(request.Facts) == 0:
		result.State = AIFieldMissingInputs
	case service.Fields == nil:
		result.State, answer.Reason = AIFieldUnavailable, "not_configured"
	default:
		release, free := holdField(actor)
		if !free {
			result.State, answer.Reason = AIFieldLimited, "user_concurrency"
			break
		}
		answer, err = service.Fields.Write(ctx, FieldCaller{TenantID: actor.TenantID, UserID: actor.UserID}, request)
		release()
		switch {
		case err != nil:
			log.Printf("[report templates] AI field: chat backend: %v", err)
			answer = FieldAnswer{Reason: "chat_backend"}
			if ctx.Err() != nil {
				answer.Reason = "request_ended"
			}
			result.State = AIFieldUnavailable
		case answer.Status == AIFieldWritten:
			used, ok := usedFacts(answer, request, sent)
			if !ok {
				log.Printf("[report templates] AI field: the text of the chat backend is not made of the facts sent")
				result.State, answer.Reason = AIFieldUnavailable, "text_not_from_facts"
				break
			}
			result.State, result.Text = AIFieldWritten, strings.TrimSpace(answer.Text)
			seen := map[entity.Text]bool{}
			for _, fact := range used {
				result.Sources = append(result.Sources, fact.Source)
				result.Predicted = result.Predicted || fact.Predicted
				for _, caution := range fact.Cautions {
					if !seen[caution] {
						seen[caution] = true
						result.Cautions = append(result.Cautions, caution)
					}
				}
			}
		default:
			result.State = answer.Status
		}
	}
	if result.State != AIFieldWritten {
		result.Reason = aiFieldReason(result.State, answer.Reason, answer.Detail)
	}
	if err := service.logAIField(ctx, actor, template, result, answer, len(request.Facts)); err != nil {
		// Not logged: not shown.
		result.State, result.Text, result.Reason = AIFieldUnavailable, "", aiFieldReason(AIFieldUnavailable, "", nil)
		result.Sources, result.Cautions, result.Predicted = []entity.Source{}, []entity.Text{}, false
	}
	return result, nil
}

// usedFacts are the facts the text names, in order, when each is one that was sent,
// named once, and stands in the text word for word after the one before it.
func usedFacts(answer FieldAnswer, request FieldRequest, sent map[string]entity.AIFact) ([]entity.AIFact, bool) {
	phrases := map[string]string{}
	for _, fact := range request.Facts {
		phrases[fact.ID] = asFact(fact.Phrase)
	}
	used, seen, rest := []entity.AIFact{}, map[string]bool{}, answer.Text
	for _, number := range answer.Facts {
		phrase, known := phrases[number]
		if !known || seen[number] || phrase == "" {
			return nil, false
		}
		at := strings.Index(rest, phrase)
		if at < 0 {
			// The chat backend gives a capital to the first letter of a sentence.
			first, size := utf8.DecodeRuneInString(phrase)
			phrase = string(unicode.ToUpper(first)) + phrase[size:]
			at = strings.Index(rest, phrase)
		}
		if at < 0 {
			return nil, false
		}
		seen[number], rest = true, rest[at+len(phrase):]
		used = append(used, sent[number])
	}
	return used, len(used) > 0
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
