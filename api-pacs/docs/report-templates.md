# Report templates

A user types a dot phrase (`.coro`) in the viewer chat, answers a few questions, and gets a short report filled from
the stored results. This is the server part: templates, access to the element registry of study-service, and filling.
No language model takes part. Nothing is written to the exam.

## Switches

| Variable | Service | Default |
|---|---|---|
| `REPORT_TEMPLATES_ENABLED` | api-pacs | `false`: the routes answer 404 and the permissions are not in the catalog |
| `REPORT_ELEMENTS_ENABLED` | study-service (cardio-agent) | `false`: api-pacs answers 503 `REPORT_ELEMENTS_UNAVAILABLE` |

`STUDY_SERVICE_BASE_URL` and `STUDY_SERVICE_OPERATOR_TOKEN` are those of the stored results. Migration 000032 must run
before the switch is turned on.

## Who may do what

| Permission | Held by | Allows |
|---|---|---|
| `report_templates.use` | every account | use templates; create, edit and delete one's own |
| `report_templates.share` | every account | share one's own with the workspace |
| `report_templates.manage` | OWNER, ADMIN, custom roles that grant it | stop the sharing of anybody's template |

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
