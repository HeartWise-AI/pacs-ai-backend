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

	"api-pacs/infrastructures/database/postgresql"
	postgresqlTypes "api-pacs/infrastructures/database/postgresql/types"
	"api-pacs/infrastructures/providers/sdk/firebaseadmin"
	"api-pacs/interfaces/http/rest"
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

	// Events the AI usage log could not accept (set aside, not in the chain).
	// List them, send one back to the chain once its cause is fixed, or close
	// it for good:
	//   api-pacs medlog-set-aside <tenant-id>
	//   api-pacs medlog-requeue <tenant-id> <event-id>
	//   api-pacs medlog-acknowledge <tenant-id> <event-id> <reason>
	if len(os.Args) > 2 && os.Args[1] == "medlog-set-aside" ||
		len(os.Args) == 4 && os.Args[1] == "medlog-requeue" ||
		len(os.Args) == 5 && os.Args[1] == "medlog-acknowledge" {
		os.Exit(medlogSetAside(os.Args[1], os.Args[2:]))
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

// medlogSetAside runs the medlog-set-aside, medlog-requeue and
// medlog-acknowledge commands.
func medlogSetAside(command string, args []string) int {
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
	ctx := context.Background()
	var err error
	switch command {
	case "medlog-requeue":
		err = medlog.Requeue(ctx, database.Conn, args[0], args[1])
	case "medlog-acknowledge":
		err = medlog.Acknowledge(ctx, database.Conn, args[0], args[1], args[2])
	default:
		var events []medlog.SetAsideEvent
		if events, err = medlog.ListSetAside(ctx, database.Conn, args[0]); err == nil {
			out, _ := json.Marshal(events)
			fmt.Println(string(out))
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, command+" failed:", err)
		return 1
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
