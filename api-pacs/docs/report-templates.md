# Report templates

A user types a dot phrase (`.coro`) in the viewer chat, answers a few questions, and gets a short report filled from
the stored results. This is the server part: templates, access to the element registry of study-service, and filling.
No language model takes part, except in an AI field (below, off by default). Nothing is written to the exam.

## Switches

| Variable | Service | Default |
|---|---|---|
| `REPORT_TEMPLATES_ENABLED` | api-pacs | `false`: the routes answer 404 and the permissions are not in the catalog |
| `REPORT_ELEMENTS_ENABLED` | study-service (cardio-agent) | `false`: api-pacs answers 503 `REPORT_ELEMENTS_UNAVAILABLE` |
| `REPORT_TEMPLATE_AI_FIELDS_ENABLED` | api-pacs | `false`: a template with an AI field is refused, a stored one is not rendered, the generate route answers 404 |
| `TEMPLATE_AI_FIELDS` | medical-agent (cardio-agent backend) | `false`: its route does not exist; api-pacs then answers the field as `unavailable` |

`STUDY_SERVICE_BASE_URL` and `STUDY_SERVICE_OPERATOR_TOKEN` are those of the stored results. Migration 000032 must run
before the switch is turned on.

## Who may do what

| Permission | Held by | Allows |
|---|---|---|
| `report_templates.use` | every account | use templates; create, edit and delete one's own |
| `report_templates.share` | every account | share one's own with the workspace |
| `report_templates.manage` | OWNER, ADMIN, custom roles that grant it | stop the sharing of anybody's template; share one's own that holds an AI field, and change that field while it is shared |

Only the owner edits a template. Built-in templates (`BuiltIn.go`) are read-only; anybody may duplicate them. A template
of another workspace, or a private one of another member, answers 404.

## Dot phrases

A dot phrase names one template for a user, among their own, those of the workspace and the built-in ones. A second one
is refused with 409 `REPORT_DOT_PHRASE_TAKEN`. Sharing is refused too when another member has the phrase in a private
template; the answer then does not say whose. A built-in template added in a later version may have a phrase that a user
already has: check the stored phrases before shipping one.

A user keeps at most 200 templates in a workspace; one more is refused with 409 `REPORT_TEMPLATE_LIMIT`. The list gives
the user's own first, then at most 5000 in all.

## Content

Sections in order. The content of a section is a list of items: `text`, `element` (an id of the registry), `question`,
and `break`, which starts a new line. Section options: `showIf`, a condition on an answer or on whether an element has a
value; `ifNoResult`, what to do with a value nobody gave: write "non évalué" (`not_assessed`), leave it out (`omit`,
listed in `omitted`), or ask the user (`ask`). `omit` never drops a value that was found: a line goes only when nothing on
it has a value. Between the user's own words the missing value reads "non évalué", so that no gap is left.

A question with options is a choice: one option, or several with `"multiple": true`. Each option has its French and English
text, which is what the report writes. Several options are listed in the order of the template ("IVA, Cx et CD"); the user's own
words come last. Nothing is preselected, and no result of a model answers a question. `multiple` needs at least one option. An
answer to such a question is `{"options": ["lad", "rca"]}`, with a `text` or not; `{"option": "lad"}`, from a viewer that does
not know `multiple`, is accepted. `options` for a question without `multiple` is refused. A condition on such a question holds
when one of its options is chosen.

An option with `"exclusive": true` (only with `multiple`) is chosen alone: with another option or words of the user the answer is
refused. Its `sentence` is then the whole answer in the report. `before`, on a question, are the words written before the answer;
they are left out for such a sentence, and for a skipped question that has `ifSkipped`, which is written instead. So "no stent"
and a skipped question never read as a stent implanted.

In `.coro`, "ICP réalisée pendant l'examen" opens the section of the PCI, where the user ticks the stented vessels, or "aucun stent". A copy made
before that keeps what it had: its author adds the questions with Insert, Questions.

The antithrombotic treatment of `.coro` is one of: aspirin + clopidogrel, aspirin + ticagrelor, aspirin + prasugrel, DOAC with
aspirin and clopidogrel (named "Atrial fibrillation"), each with its durations; aspirin alone for now; antiplatelet treatment
unchanged. "AAS et clopidogrel" and "AAS et ticagrélor", without a duration, are of its first version: a stored copy keeps them,
and a report begun with that version is filled with it to the end (`entity.ForAnswers`).

Element ids must exist when they are added. One that the registry drops later stays in the template and reads "non
évalué". Texts with a full date, a health insurance number or a number of six digits or more are refused. This check
does not find names. The last 20 versions are kept. Changes are logged in MedLog (`report-template`), without the text.

## Filling

`POST /v1/report-templates/{id}/render` with the study and the answers so far returns every sentence in French and
English with its source, and the questions still to ask (`pending`). The viewer calls it again with the answers.

A question without an answer reads "à préciser" (`to_complete`); one the user skipped reads "non précisé"
(`not_specified`). A section whose condition was never decided (question skipped, not answered or answered in the user's
own words; value missing) is listed in `omitted` with the reason. Another choice is a decision: nothing is listed.

Inside a sentence, a skipped answer names its question: "par voie d'abord non précisée, complication non précisée". The
French gender and number of the label is the optional `agreement` of the question (`f`, `m`, `fp`, `mp`); without it the
sentence reads "(Voie d'abord : non précisé)".

- Models: api-pacs sends study-service the list of models the role may see, by the rule of the stored results. A model
  that cannot be decided is left out. `"all"` is sent only for a user who may see every model. A client cannot name models.
  A value read from a run of a version the role may not see is taken out of the answer, and a newer run of such a
  version is not told.
- Study: the rule of the stored results. The private upload of another user answers 404; an exam of another tenant reads as
  one without results. An answer of study-service for another study is refused.
- The words are those of the registry. The label ("IVA") is separated from the rest for the layout, and the last full
  stop is dropped. The text of a vessel line is the registry's `shortText`, which does not repeat the name in the label;
  without one it is the sentence.
- `oncePerReport` lists the remarks at the end of the sentence that other elements repeat word for word ("This sum has not
  been evaluated..."): the report says each of them once, at its first place.
- `source.provenance` says how the model got the value. `source.newerRun` (`status` failed, running or not_finished) says
  that a later run of the model gave no result: the viewer must show it, since the value is of the run before.
- Predicted FFR/iFR is always alone on its line, marked `predicted`.

## AI fields

An item of type `ai` is a line that summarizes results of the exam: the chat model plans what it says, code writes every word (below):
`{"type": "ai", "ai": {"id": "conclusion", "label": {...}, "prompt": "...", "inputs": ["diseased_vessel_count", "syntax_band"]}}`.
`prompt` is the author's request, at most 500 characters. The request and the label are refused when they hold a character that
is not printed (control, zero-width, direction mark, line separator), a full date, a date with the name of its month, a health
insurance or social insurance number, a long number, a number after the name of a record, an e-mail address, a telephone
number, a postal code, an initial and a name, or a name (in lower case too) after a title or after "patient:". They are read in one writing (accents, full-width digits,
spaces that do not break, dashes) and stored with composed accents.

A name that stands alone is looked for in the request, which is what the model receives. No list knows every name, so the rule
is the other way round (`entity/AIName.go`): a capitalised word of three letters or more that does not start a sentence, or a
word of four letters or more in capitals anywhere, is refused unless it is a known clinical word, eponym, acronym or model
name. The answer is 422 with `{"field", "reason": "name", "word"}`; the author removes the name, or writes the word in lower
case. It misses a name in lower case, a name alone at the start of a sentence, a very short name, and a person who bears a
known word (Bazett). The request is checked again each time before it is sent.

`inputs` are
element ids of the registry, at most 40; without them the field reads every element the sections of the report write, with the
same limit (a template that would read more is refused, nothing is cut). At most 5 fields in a template.

A field belongs to the report, not to the template alone: a section that is hidden, or that its condition (`showIf`) leaves out
of this report, is not read. Its field does not exist, its elements are not read by a field without inputs, and an input the
template writes only there is listed in `missing` ("section not in this report").

The request is stored with the template, so only the owner of a template sets it; nobody edits a built-in template, and none
has an AI field. Every member who uses a shared template sends its request to the model, and every account may share, so
**sharing** a template that holds an AI field (in a hidden section too) needs `report_templates.manage`. So does changing what
the model reads in a **shared** one: the request, label or inputs of a field, or the elements, conditions and questions around
it. Without it the answer is 403 `REPORT_TEMPLATE_AI_SHARE`. The change is logged in MedLog as `ai_prompt_changed` beside
`updated`. Taking every AI field out needs no more than being the owner. A template that was shared, or saved in another
version, between the check and the write is refused with 409 `REPORT_TEMPLATE_CHANGED`.

An AI field joins a template as a field of its own. The Conclusion of `.coro` stays computed (`diseased_vessel_count`,
`syntax_band`, no model) and is the default; an author adds an AI field for what the computed fields do not give. It reads
what the resolver reads: the diagnostic phase only. A text with a result of an angiogram always says so, in its `cautions`: "Results of the diagnostic phase only, without those after angioplasty." when the exam is known to have a PCI (a completed or declared post-PCI run, a treated side in a phase plan), "Results of the diagnostic phase only." for every other exam, also when no PCI was seen. Templates do not read post-PCI results of a model yet: the PCI section of `.coro` holds only what the user ticks.

### What the model receives, and who writes the text

A **fact** is the line a report element renders for this exam, whole (`entity.AIFacts`). For a coronary vessel the degree of
each segment travels with it (name, severity, percent), for `diseased_vessel_count` the vessels counted, and for every fact
whether its run read only a part of the exam (`provisional`). `missing` names the results the field reads that the exam does
not have, and says when there is one of a provisional run that a report does not use. Nothing names the exam, a run, the
user, the workspace or a person.

The model plans and code writes. In the chat backend (cardio-agent `backend/src/template_fields`):

1. code merges what the results say of each coronary segment (two models, a vessel line and the count): the worst reading is
   kept, and a vessel that only the count finds diseased is named with "severity not specified". From this one picture it
   computes what is true of the whole, with the thresholds and the severity scale of the report: vessels diseased,
   non-severe, no significant stenosis, left main. "Non-severe" or "no significant stenosis" needs a final result for each of
   the four main vessels;
2. the model gets the request, the lines and these statements, and returns a plan in JSON: up to eight sentences, each of a
   kind from a closed list (overall statement, lesions, vessels without a significant stenosis, left main, other findings, what is
   not available) with the ids of the results it is about, and four options (short or full, percentages, segments, joined);
3. an unknown kind, option or id, or a result in a kind that does not fit it, refuses the plan. The model gets one more attempt,
   then the default plan is used. `writtenBy` is `ai` or `rule`: a text by rule is shown as such;
4. code writes every word of the text, in French or English. No word of the model is shown. Whatever the plan, a text about
   the coronary arteries names every severe, critical or occluded lesion, a diseased left main and a chronic occlusion, and says
   which vessels are missing, read in part or provisional: these are never said to be without a stenosis.

Acute or chronic, symptoms, cause, history, advice and treatment are not in the results and have no kind; when the request asks
for them, `cautions` says which part is not written.

api-pacs looks at the text again (`entity.CheckAIText`): one line without markup, no identifier, only results that were sent, no
number that is not in the results used, and a text about the coronary arteries is written from every result sent that finds a
severe lesion. A text that fails is not shown (`unavailable`).

What a field read and left out is returned in `notIncluded` and shown to the user. The vessel count and the SYNTAX band are
computed elements: put them in the inputs instead of asking the model to count.

### One report, one text

`render` never calls the model: it returns the line empty, with `state: "ai_field"`, `aiField` (the id) and `aiBasis`. The
basis names what a text of that field is written from in this report: the exam, the version of the template, the field as stored, and
for each element it reads the line in both languages, the run it comes from and whether that run is provisional, or why it has no result. The viewer calls
`POST /v1/report-templates/{id}/ai-fields/{fieldId}/generate` with `{studyInstanceUID, language, basis, answers}`: the basis of
the sentence it shows and the answers of that report. api-pacs reads the exam again as `render` does; when the basis is no
longer that of the exam (a new run, another result, another version of the template, another answer) the model is not asked
and the state is `out_of_date`. The answer carries `basis` and `templateVersion`: the viewer shows a text only beside the
sentence with the same basis. A client cannot send the request, the inputs or facts: an unknown field of the body is refused.

| `state` | Meaning |
|---|---|
| `written` | `text` is the field, `writtenBy` who wrote it; `sources` are the runs and rules of the facts in it; `cautions` and `predicted` are theirs and are shown with it; `notIncluded` are the facts read and left out |
| `refused` | no fact answers the request, or a text held an identifier; `reason` says which, in French and English |
| `missing_inputs` | this exam has no result for any element the field reads; `missing` lists them |
| `out_of_date` | the report the request was made from is not the report of the exam any more: render again, then ask |
| `unavailable` | the model did not answer, the chat backend is not set up, its answer did not pass the check here, or the use cannot be logged (then the model is not asked) |
| `limited` | too many requests of this user (2 in flight through api-pacs) or of this workspace (chat backend: rate, calls in flight, calls a day) |

`text` is empty unless `state` is `written`. `missing` also lists the results a written field could not read.

Each request that is not `out_of_date` is logged in MedLog (`report-template`, status `ai_field`): outcome, reason code, number of facts sent and used,
language, rules version, model, token counts (reason `written_by_rule` when the text is not of the model). Never the request, a fact or the text. The event is written also when the
user's request ended while the model was writing; a use that cannot be logged returns no text.
