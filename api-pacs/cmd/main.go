/*
|--------------------------------------------------------------------------
| Main
|--------------------------------------------------------------------------
|
| This is the entry point for listeners of the project.
| You can create and run goroutines for event listeners below before the HTTP listener.
|
*/
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"

	"github.com/google/uuid"

	"api-pacs/infrastructures/database/postgresql"
	postgresqlTypes "api-pacs/infrastructures/database/postgresql/types"
	"api-pacs/infrastructures/providers/sdk/firebaseadmin"
	"api-pacs/interfaces/http/rest"
	"api-pacs/internal/deploymentaudit"
	"api-pacs/internal/logredact"
	"api-pacs/internal/medlog"
	inferenceRepository "api-pacs/module/inference/infrastructure/repository"
	inferenceService "api-pacs/module/inference/infrastructure/service"
	orthancRepository "api-pacs/module/orthanc/infrastructure/repository"
	orthancService "api-pacs/module/orthanc/infrastructure/service"
)

const defaultAppTimezone = "America/Toronto"

func init() {
	// Local development may use .env; production injects the environment.
	if err := godotenv.Load(); err != nil && !errors.Is(err, os.ErrNotExist) {
		panic(err)
	}
}

func main() {
	// Every log line goes through the redactor: DICOM UIDs become a keyed hash
	// and patient demographics are dropped (see internal/logredact).
	log.SetOutput(logredact.NewWriter(os.Stderr))

	// Prints the log form of a UID, to find its lines in the logs:
	//   api-pacs log-hash <uid>
	if len(os.Args) > 2 && os.Args[1] == "log-hash" {
		// Without a shared key every process draws its own, and the hash
		// printed here would not match the server's lines.
		if strings.TrimSpace(os.Getenv(logredact.KeyEnv)) == "" {
			fmt.Fprintln(os.Stderr, "log-hash needs "+logredact.KeyEnv+": without it the server hashes with a random per-process key")
			os.Exit(1)
		}
		fmt.Println(logredact.UID(os.Args[2]))
		return
	}

	// One-off admin command, run in the api-pacs container:
	//   api-pacs backfill-orthanc-tenant-studies [--dry-run]
	// assigns every study in the shared Orthanc to its tenant and prints a report.
	if len(os.Args) > 1 && os.Args[1] == "backfill-orthanc-tenant-studies" {
		os.Exit(backfillOrthancTenantStudies(len(os.Args) > 2 && os.Args[2] == "--dry-run"))
	}

	// Verifies the AI usage log hash chain of a tenant, from Elasticsearch,
	// against the chain head in Postgres:
	//   api-pacs medlog-verify <tenant-id>
	if len(os.Args) > 2 && os.Args[1] == "medlog-verify" {
		os.Exit(medlogVerify(os.Args[2]))
	}

	// A7.4 deployment audit cutover operator commands (read-only preflight by
	// default; activation is explicit and per-site). Live site execution stays
	// under #851 authorization.
	//   api-pacs deployment-audit-preflight
	//   api-pacs deployment-audit-cutover quiesce|activate|abort|rollback [token]
	if len(os.Args) > 1 && os.Args[1] == "deployment-audit-preflight" {
		os.Exit(deploymentAuditPreflight())
	}
	if len(os.Args) > 2 && os.Args[1] == "deployment-audit-cutover" {
		os.Exit(deploymentAuditCutover(os.Args[2:]))
	}

	// Logs the stored model votes of a tenant in the AI usage log, once:
	//   api-pacs medlog-backfill-feedback <tenant-id>
	// States, once, the trigger code of every logged model-run event that has
	// no trigger field (appended annotations; stored events are not changed):
	//   api-pacs medlog-annotate-triggers <tenant-id>
	if len(os.Args) > 2 && os.Args[1] == "medlog-annotate-triggers" {
		os.Exit(medlogAnnotateTriggers(os.Args[2]))
	}
	if len(os.Args) > 2 && os.Args[1] == "medlog-backfill-feedback" {
		os.Exit(medlogBackfillFeedback(os.Args[2]))
	}

	location, err := time.LoadLocation(configuredTimezone())
	if err != nil {
		log.Fatalf("[SERVER] Invalid timezone: %v", err)
	}
	time.Local = location

	// rest port
	restPort, err := strconv.Atoi(os.Getenv("API_URL_REST_PORT"))
	if err != nil {
		log.Fatalf("[SERVER] Invalid port")
	}
	if len(fmt.Sprintf("%d", restPort)) == 0 {
		restPort = 8000 // default grpcPort is 8000 if not set
	}

	// serve rest server
	rest.ChiRouter().Serve(restPort)
}

func configuredTimezone() string {
	value := os.Getenv("APP_TIMEZONE")
	if value == "" {
		return defaultAppTimezone
	}

	return value
}

func backfillOrthancTenantStudies(dryRun bool) int {
	database := &postgresql.PostgreSQLDBHandler{}
	if err := database.Connect(postgresqlTypes.ConnectionParams{
		DBHost:     os.Getenv("POSTGRES_DB_HOST"),
		DBPort:     os.Getenv("POSTGRES_DB_PORT"),
		DBDatabase: os.Getenv("POSTGRES_DB_DATABASE"),
		DBUsername: os.Getenv("POSTGRES_DB_USERNAME"),
		DBPassword: os.Getenv("POSTGRES_DB_PASSWORD"),
	}); err != nil {
		fmt.Fprintln(os.Stderr, "cannot connect to postgresql:", err)
		return 1
	}
	sync := &orthancService.TenantStudySync{
		Store: &orthancRepository.OrthancTenantStudyRepository{
			PostgresSQLDBHandlerInterface: database,
			DefaultTenantID:               orthancRepository.DefaultTenantID(),
		},
		Uploads:         &orthancRepository.OrthancStudyUploadRepository{PostgresSQLDBHandlerInterface: database},
		OrthancBaseURL:  os.Getenv("ORTHANC_BASE_URL"),
		DefaultTenantID: orthancRepository.DefaultTenantID(),
		DryRun:          dryRun,
	}
	report, err := sync.Backfill(context.Background())
	out, _ := json.Marshal(struct {
		DryRun bool `json:"dryRun"`
		orthancService.TenantStudySyncReport
	}{dryRun, report})
	fmt.Println(string(out))
	if err != nil {
		fmt.Fprintln(os.Stderr, "backfill failed:", err)
		return 1
	}
	return 0
}

func deploymentCutoverFromEnv() (*medlog.CutoverService, error) {
	database := &postgresql.PostgreSQLDBHandler{}
	if err := database.Connect(postgresqlTypes.ConnectionParams{
		DBHost:     os.Getenv("POSTGRES_DB_HOST"),
		DBPort:     os.Getenv("POSTGRES_DB_PORT"),
		DBDatabase: os.Getenv("POSTGRES_DB_DATABASE"),
		DBUsername: os.Getenv("POSTGRES_DB_USERNAME"),
		DBPassword: os.Getenv("POSTGRES_DB_PASSWORD"),
	}); err != nil {
		return nil, err
	}
	return &medlog.CutoverService{
		Store:  &medlog.PostgresCutoverStore{DB: database.Conn},
		A5:     &deploymentaudit.PreflightInspector{DB: database.Conn},
		SiteID: strings.TrimSpace(os.Getenv("PACS_SITE_ID")),
	}, nil
}

func deploymentAuditPreflight() int {
	svc, err := deploymentCutoverFromEnv()
	if err != nil {
		fmt.Fprintln(os.Stderr, "cannot connect to postgresql")
		return 1
	}
	report, err := svc.Preflight(context.Background(), os.Getenv(medlog.WriterEnv))
	out, _ := json.Marshal(report)
	fmt.Println(string(out))
	if err != nil {
		return 1
	}
	if !report.Ready {
		return 2
	}
	return 0
}

func deploymentAuditCutover(args []string) int {
	svc, err := deploymentCutoverFromEnv()
	if err != nil {
		fmt.Fprintln(os.Stderr, "cannot connect to postgresql")
		return 1
	}
	action := strings.ToLower(strings.TrimSpace(args[0]))
	token := ""
	if len(args) > 1 {
		token = strings.TrimSpace(args[1])
	}
	ctx := context.Background()
	var gate medlog.CutoverGate
	switch action {
	case "quiesce":
		if token == "" {
			token = uuid.NewString()
		}
		gate, err = svc.BeginQuiesce(ctx, token)
		if err == nil {
			fmt.Fprintf(os.Stderr, "quiesce_token=%s\n", token)
		}
	case "activate":
		if token == "" {
			fmt.Fprintln(os.Stderr, "activate requires the quiesce token")
			return 1
		}
		gate, err = svc.Activate(ctx, token)
	case "abort":
		// Tokenless abort succeeds only when quiesce has already expired
		// (store expire path). Unexpired quiesce still requires the token.
		gate, err = svc.AbortQuiesce(ctx, token)
	case "rollback":
		gate, err = svc.Rollback(ctx)
	default:
		fmt.Fprintln(os.Stderr, "usage: deployment-audit-cutover quiesce|activate|abort|rollback [token] (abort token optional when quiesce expired)")
		return 1
	}
	out, _ := json.Marshal(struct {
		State      string `json:"state"`
		Generation int64  `json:"generation"`
		ReasonCode string `json:"reasonCode,omitempty"`
	}{State: gate.State, Generation: gate.Generation, ReasonCode: errString(err)})
	fmt.Println(string(out))
	if err != nil {
		return 2
	}
	return 0
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func medlogVerify(tenantID string) int {
	database := &postgresql.PostgreSQLDBHandler{}
	if err := database.Connect(postgresqlTypes.ConnectionParams{
		DBHost:     os.Getenv("POSTGRES_DB_HOST"),
		DBPort:     os.Getenv("POSTGRES_DB_PORT"),
		DBDatabase: os.Getenv("POSTGRES_DB_DATABASE"),
		DBUsername: os.Getenv("POSTGRES_DB_USERNAME"),
		DBPassword: os.Getenv("POSTGRES_DB_PASSWORD"),
	}); err != nil {
		fmt.Fprintln(os.Stderr, "cannot connect to postgresql:", err)
		return 1
	}
	source := &medlog.ElasticsearchSource{
		URL:      os.Getenv("ELASTICSEARCH_URL"),
		Username: os.Getenv("ELASTICSEARCH_USERNAME"),
		Password: os.Getenv("ELASTICSEARCH_PASSWORD"),
		TenantID: tenantID,
	}
	report, err := medlog.Verify(context.Background(), database.Conn, tenantID, source)
	out, _ := json.Marshal(report)
	fmt.Println(string(out))
	if err != nil {
		fmt.Fprintln(os.Stderr, "verify failed:", err)
		return 1
	}
	if !report.OK {
		return 2
	}
	return 0
}

func medlogBackfillFeedback(tenantID string) int {
	ctx := context.Background()
	database := &postgresql.PostgreSQLDBHandler{}
	if err := database.Connect(postgresqlTypes.ConnectionParams{
		DBHost:     os.Getenv("POSTGRES_DB_HOST"),
		DBPort:     os.Getenv("POSTGRES_DB_PORT"),
		DBDatabase: os.Getenv("POSTGRES_DB_DATABASE"),
		DBUsername: os.Getenv("POSTGRES_DB_USERNAME"),
		DBPassword: os.Getenv("POSTGRES_DB_PASSWORD"),
	}); err != nil {
		fmt.Fprintln(os.Stderr, "cannot connect to postgresql:", err)
		return 1
	}
	firebase, err := firebaseadmin.NewApp(ctx, os.Getenv("FIREBASE_CONFIG_FILE_PATH"), os.Getenv("FIREBASE_PROJECT_ID"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "cannot initialise firebase:", err)
		return 1
	}
	report, err := inferenceService.BackfillModelFeedback(ctx,
		&inferenceRepository.InferenceQueryRepository{FirebaseAdminSDK: firebase},
		&medlog.Recorder{DB: database.Conn}, tenantID)
	out, _ := json.Marshal(report)
	fmt.Println(string(out))
	if err != nil {
		fmt.Fprintln(os.Stderr, "back-fill failed:", err)
		return 1
	}
	return 0
}

func medlogAnnotateTriggers(tenantID string) int {
	database := &postgresql.PostgreSQLDBHandler{}
	if err := database.Connect(postgresqlTypes.ConnectionParams{
		DBHost:     os.Getenv("POSTGRES_DB_HOST"),
		DBPort:     os.Getenv("POSTGRES_DB_PORT"),
		DBDatabase: os.Getenv("POSTGRES_DB_DATABASE"),
		DBUsername: os.Getenv("POSTGRES_DB_USERNAME"),
		DBPassword: os.Getenv("POSTGRES_DB_PASSWORD"),
	}); err != nil {
		fmt.Fprintln(os.Stderr, "cannot connect to postgresql:", err)
		return 1
	}
	report, err := medlog.AnnotateTriggers(context.Background(), database.Conn, tenantID)
	out, _ := json.Marshal(report)
	fmt.Println(string(out))
	if err != nil {
		fmt.Fprintln(os.Stderr, "annotate failed:", err)
		return 1
	}
	return 0
}
