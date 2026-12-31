package types

// RunLabel is one label on a model run. Label is the text as typed; Key is
// its case-insensitive form, used to match and to query.
type RunLabel struct {
	Label     string  `json:"label"`
	Key       string  `json:"key"`
	Source    string  `json:"source"`
	CreatedBy *string `json:"createdBy"`
	CreatedAt *string `json:"createdAt"`
}

// StudyServiceJobLabels is study-service's GET/POST/DELETE /jobs/{id}/labels body.
type StudyServiceJobLabels struct {
	JobID            string     `json:"jobId"`
	StudyInstanceUID string     `json:"studyInstanceUID"`
	ModelName        string     `json:"modelName"`
	ModelVersion     *string    `json:"modelVersion"`
	Modality         string     `json:"modality"`
	Labels           []RunLabel `json:"labels"`
	// RunPhase is the phase the run counts as with these labels and
	// StoredRunPhase the one of its dispatch; "" from a study-service that
	// predates them.
	RunPhase       string `json:"runPhase"`
	StoredRunPhase string `json:"storedRunPhase"`
}

// RunLabels is the viewer's view of the labels of one run.
type RunLabels struct {
	StudyInstanceUID  string     `json:"studyInstanceUID"`
	StudyServiceJobID string     `json:"studyServiceJobId"`
	ModelName         string     `json:"modelName"`
	Modality          string     `json:"modality"`
	Labels            []RunLabel `json:"labels"`
}

// RunLabelCatalogEntry is a label the tenant has used, with the number of
// runs that carry it now.
type RunLabelCatalogEntry struct {
	Label      string  `json:"label"`
	Key        string  `json:"key"`
	RunCount   int     `json:"runCount"`
	LastUsedAt *string `json:"lastUsedAt"`
}

// RunLabelCatalog lists the tenant's labels, most recently used first. It
// only feeds suggestions: any text can be a label.
type RunLabelCatalog struct {
	Labels []RunLabelCatalogEntry `json:"labels"`
}

// GetRunLabels scopes a label read to one tenant study and study-service job.
type GetRunLabels struct {
	TenantID          string
	StudyInstanceUID  string
	StudyServiceJobID string
	// AllowModel, when set, must accept the run's model-info modelId.
	AllowModel func(modelID string) bool
}

// RunLabelAudit is what study-service needs to log a label change in the AI
// usage log: the api-pacs execution that dispatched the job (its MedLog
// run_id; empty when api-pacs did not dispatch it) and the caller's role.
type RunLabelAudit struct {
	ExecutionID string
	RaterRole   string
}

// ChangeRunLabel adds, removes or replaces one label of a run on behalf of
// UserID.
type ChangeRunLabel struct {
	GetRunLabels
	UserID string
	Label  string
	// ReplaceWith is the label put in the place of Label (replacing only).
	ReplaceWith string
}

// Values of phaseSource and selectedBy.
const (
	PhaseSourceLabel = "label"
	SelectedByPerson = "person"
	SelectedByRule   = "rule"
)

// RunChoice is the choice of a run as the best result by a person. NewerRun
// is a completed run made after it, which the choice keeps from standing.
type RunChoice struct {
	ChosenBy *string   `json:"chosenBy"`
	ChosenAt *string   `json:"chosenAt"`
	NewerRun *NewerRun `json:"newerRun"`
}

// NewerRun names a completed run made after the chosen one.
type NewerRun struct {
	JobID       string  `json:"jobId"`
	CompletedAt *string `json:"completedAt"`
}

// ChooseBestRun chooses a run as the best result of its exam, model and
// phase on behalf of UserID, or undoes that choice.
type ChooseBestRun struct {
	GetRunLabels
	UserID string
}

// StudyServiceBestRun is study-service's PUT/DELETE /jobs/{id}/best-run body.
type StudyServiceBestRun struct {
	JobID            string  `json:"jobId"`
	StudyInstanceUID string  `json:"studyInstanceUID"`
	ModelName        string  `json:"modelName"`
	Modality         string  `json:"modality"`
	RunPhase         string  `json:"runPhase"`
	ChosenBy         *string `json:"chosenBy"`
	ChosenAt         *string `json:"chosenAt"`
}

// BestRun is the answer to a choice: ChosenBy and ChosenAt are null once it
// is undone (the automatic rule decides again).
type BestRun struct {
	StudyInstanceUID  string  `json:"studyInstanceUID"`
	StudyServiceJobID string  `json:"studyServiceJobId"`
	ModelName         string  `json:"modelName"`
	Modality          string  `json:"modality"`
	RunPhase          string  `json:"runPhase"`
	ChosenBy          *string `json:"chosenBy"`
	ChosenAt          *string `json:"chosenAt"`
}
