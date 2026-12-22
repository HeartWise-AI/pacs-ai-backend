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
	"io"
	"log"
	"maps"
	"os"
	"slices"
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

	if code, isCommand := runCommand(os.Args[1:], commands, os.Stderr); isCommand {
		os.Exit(code)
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

// command is a one-off command run in the api-pacs container instead of the
// server: api-pacs <name> <arguments>.
type command struct {
	usage string
	// least and most bound the number of arguments.
	least, most int
	run         func(args []string) int
	// flags, when set, are the only arguments accepted.
	flags []string
}

var commands = map[string]command{
	// Prints the log form of a UID, to find its lines in the logs.
	"log-hash": {usage: "<uid>", least: 1, most: 1, run: logHash},
	// Assigns every study in the shared Orthanc to its tenant and prints a report.
	"backfill-orthanc-tenant-studies": {usage: "[--dry-run]", most: 1, flags: []string{"--dry-run"},
		run: func(args []string) int { return backfillOrthancTenantStudies(len(args) > 0) }},
	// Verifies the AI usage log hash chain of a tenant, from Elasticsearch,
	// against the chain head in Postgres.
	"medlog-verify": {usage: "<tenant-id>", least: 1, most: 1, run: func(args []string) int { return medlogVerify(args[0]) }},
	// Events the AI usage log could not accept (set aside, not in the chain).
	// List them, send one back to the chain once its cause is fixed, or close
	// it for good.
	"medlog-set-aside":   {usage: "<tenant-id>", least: 1, most: 1, run: func(args []string) int { return medlogSetAside("medlog-set-aside", args) }},
	"medlog-requeue":     {usage: "<tenant-id> <event-id>", least: 2, most: 2, run: func(args []string) int { return medlogSetAside("medlog-requeue", args) }},
	"medlog-acknowledge": {usage: `<tenant-id> <event-id> "<reason>"`, least: 3, most: 3, run: func(args []string) int { return medlogSetAside("medlog-acknowledge", args) }},
	// Logs the stored model votes of a tenant in the AI usage log, once.
	"medlog-backfill-feedback": {usage: "<tenant-id>", least: 1, most: 1, run: func(args []string) int { return medlogBackfillFeedback(args[0]) }},
	// States, once, the trigger code of every logged model-run event that has
	// no trigger field (appended annotations; stored events are not changed).
	"medlog-annotate-triggers": {usage: "<tenant-id>", least: 1, most: 1, run: func(args []string) int { return medlogAnnotateTriggers(args[0]) }},
}

// runCommand runs the command that args names; only a start without arguments
// is the server. An unknown command or wrong arguments print the usage: a typo
// must never start a second server, which would mark a running model deployment
// interrupted.
func runCommand(args []string, commands map[string]command, stderr io.Writer) (code int, isCommand bool) {
	if len(args) == 0 {
		return 0, false
	}
	name, args := args[0], args[1:]
	named, known := commands[name]
	if !known {
		fmt.Fprintf(stderr, "unknown command %s; without arguments api-pacs starts the server, the commands are %s\n",
			name, strings.Join(slices.Sorted(maps.Keys(commands)), ", "))
		return 64, true
	}
	unknownFlag := func(arg string) bool { return named.flags != nil && !slices.Contains(named.flags, arg) }
	if len(args) < named.least || len(args) > named.most || slices.ContainsFunc(args, unknownFlag) {
		fmt.Fprintf(stderr, "usage: api-pacs %s %s\n", name, named.usage)
		return 64, true
	}
	return named.run(args), true
}

func logHash(args []string) int {
	// Without a shared key every process draws its own, and the hash printed
	// here would not match the server's lines.
	if strings.TrimSpace(os.Getenv(logredact.KeyEnv)) == "" {
		fmt.Fprintln(os.Stderr, "log-hash needs "+logredact.KeyEnv+": without it the server hashes with a random per-process key")
		return 1
	}
	fmt.Println(logredact.UID(args[0]))
	return 0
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
