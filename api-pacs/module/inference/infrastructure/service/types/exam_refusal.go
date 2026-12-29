package types

import apiError "api-pacs/internal/errors"

// ExamRefusalCodes are the codes of examRefusal: a run refused because its
// exam is not complete. All of them are conflicts (409) the caller may retry.
var ExamRefusalCodes = []string{
	apiError.StudyNotAvailableLocally, apiError.StudyStillBeingRetrieved, apiError.StudyStillBeingUploaded,
	apiError.StudyNotCompleteLocally, apiError.StudyCannotBeVerified,
}

// ExamRefusalMessage is the text sent with a code of examRefusal; empty for
// any other code.
func ExamRefusalMessage(code string) string {
	switch code {
	case apiError.StudyNotAvailableLocally:
		return "The study is not stored locally."
	case apiError.StudyStillBeingRetrieved:
		return "The exam is still being retrieved from the PACS. Try again in a moment."
	case apiError.StudyStillBeingUploaded:
		return "The exam is still being uploaded. Try again in a moment."
	case apiError.StudyNotCompleteLocally:
		return "The exam, or the selected series, are not completely stored on this server."
	case apiError.StudyCannotBeVerified:
		return "The exam cannot be compared with the PACS at the moment. Try again later."
	}
	return ""
}
