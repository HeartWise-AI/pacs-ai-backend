---
name: no-ai-slop-models
description: Wording rules for the text a PACS-AI model shows to a clinician (final reading, report, legend, hover text, card, chat line), in English and French. Use when adding a model, changing any sentence a model or the viewer writes about a result, or reviewing a model PR. Not for manuscripts or emails (use no-ai-slop).
---

# No AI slop in model outputs

A clinician reads a model result in a few seconds, next to the images. Every word that is not the finding costs them time, and a
caution repeated on every line stops being read. This skill is the standard for that text and the steps that keep it out for good.

It applies to every sentence a model container, study-service, the chat or the viewer writes about a result. It does not decide
thresholds, severity cut-offs or colours: those are the PI's decisions, recorded in each model's `data/model_facts.json`.

## Rules

1. **A finding reads as a finding.** Location, severity word, value: "mid LCx mild to moderate ~40%" / « Cx moyenne légère à
   modérée ~40 % ». Nothing in brackets after it.
2. **No per-line caution.** Do not write "flagged by the model", "to verify", "to check", "suggested by AI", "the model
   thinks", "possible" as decoration, or their French forms (« signalée par le modèle », « à vérifier », « à confirmer ») beside a
   finding. Removed everywhere on the PI's decision of 2026-12-28. The reader already knows the text comes from a model: the
   model name and version are on the card.
3. **One caution, in one place, when it changes what the reader does.** Example: a reading made outside the model's training
   domain (after stenting) gets one warning box at the top of that report, saying why. Not a suffix on each line.
4. **A state the PI approved keeps its exact approved words.** "(AI only)" / « (IA seule) », the possible-stent sentence, the
   SYNTAX line. Do not reword, extend or copy them to other findings.
5. **Say how it is drawn, not how it was computed.** A legend explains the mark ("Dashed outline: shown below 70%"). No logits,
   threshold names, rule versions, head names, UIDs or file names in text a clinician sees.
6. **Same thing, same word, everywhere.** The container report, the stored result, the viewer card, the template element and
   the chat use one vocabulary for vessels, segments and severities. Take the words from the model's reading code, do not retype.
7. **Numbers carry their unit and their rounding.** Follow the model's own rule for "~" and rounding. The severity word follows
   the value by the model's documented cut-offs; never a word that contradicts the number shown.
8. **French is written as French,** not translated word for word: space before « % » and « : », guillemets, sentence case, the
   site's vessel abbreviations (IVA, Cx, CD, tronc commun). The text follows the viewer's language (`?language=en|fr`).
9. **Short.** No "Please note", "It is important", "This result should be interpreted", no summary of what was just said, no
   emoji, no exclamation marks. A method note is one sentence and sits under the result, not in it.
10. **Nothing left empty.** If removing a word would leave a finding with no severity and no value (a segment marked without a
    percentage), stop and ask the PI for the word. Do not invent one and do not drop the finding.

## When you change wording

A wording change is a release, even when no number moves.

1. Find every place the phrase lives before editing: the model (`final_reading.py`, `coronary_report.py`, `report_html.py`,
   `report_compact.py`, `logic.py`, `data/model_facts.json`, README, samples), study-service report elements, the chat
   (prompts, skills, answer templates), the viewer (locales, result cards, templates). Grep for the English and the French form,
   singular, plural and both genders.
2. Change words only. Add a parity test: every non-text field of the new version equals what the previous version wrote.
3. Add a scan test that fails when a banned phrase is written again, in each repository that produces text.
4. Bump the model version, and the reading-rules version when the model has one. The viewer must read the new rules version
   **before** the model is deployed; otherwise results show "Not assessed". Deploy order: viewer, chat, model.
5. Stored results: decide and test both paths. Old results still render; where the viewer draws the text it removes the old
   words at display. Files stored as they were written (PDF, the model's own page) keep the old words: say so.
6. Rollback: check whether an older container accepts results written by the new one, and write it in the PR.
7. Show the PI one before/after example in French and in English, with invented values, before it goes live. After deploy, send
   screenshots of the full report on a de-identified demo exam.

## Review checklist (model PR)

- [ ] No banned phrase in any text the PR adds: `grep -rniE "flagged by the model|to verify|to check|signal[ée]e?s? par le mod[èe]le|[àa] v[ée]rifier" inference-models/<Model>` shows only approved sentences (rule 4), tests and history notes.
- [ ] Each finding line is location, severity word, value (rules 1, 7).
- [ ] At most one caution per report, placed once (rule 3).
- [ ] English and French both present, French typography right (rule 8).
- [ ] No internal term, identifier or UID in clinician-facing text (rule 5).
- [ ] Vocabulary matches the sibling models and the viewer card (rule 6).
- [ ] Wording change: parity test, scan test, version bump, viewer reads the new rules version, stored results render (section above).

## Missing or unclear

- No PI decision recorded for a word, cut-off or caution: ask, do not choose.
- A sentence looks like slop but is an approved state (rule 4): leave it and name it in the PR.
- All examples in tests, PRs and screenshots use invented values. No patient data, UIDs or file names.
