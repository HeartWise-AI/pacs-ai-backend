package interfaces

import (
	"context"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	apiError "api-pacs/internal/errors"
	orthancEntity "api-pacs/module/orthanc/domain/entity"
)

// RunInferenceIngestionServiceHandler run inference ingestion service handler
func RunInferenceIngestionServiceHandler() {
	inferenceCommandService := InferenceCommandServiceDI()
	interval := inferenceIngestionRunnerInterval()

	log.Printf("[Ingestion] runner interval configured minutes=%d", int(interval.Minutes()))

	tick := time.Tick(interval)
	for range tick {
		err := inferenceCommandService.ExecuteInferenceIngestionRunner(context.TODO())
		if err == nil || err.Error() == apiError.MissingRecord {
			log.Println("[Ingestion] executed inference ingestion runner")
		} else {
			log.Println("[Ingestion] error while executing inference ingestion runner:", err)
		}
	}
}

// RunInferenceIngestionRetrievalWorkerHandler run inference ingestion retrieval worker handler
func RunInferenceIngestionRetrievalWorkerHandler() {
	inferenceCommandService := InferenceCommandServiceDI()
	interval := inferenceIngestionRetrievalWorkerInterval()

	log.Printf("[Ingestion retrieval worker] interval configured minutes=%d", int(interval.Minutes()))

	tick := time.Tick(interval)
	for range tick {
		err := inferenceCommandService.ExecuteInferenceIngestionRetrievalWorker(context.TODO())
		if err == nil || err.Error() == apiError.MissingRecord {
			log.Println("[Ingestion retrieval worker] executed queued retrieval worker")
		} else {
			log.Println("[Ingestion retrieval worker] error while executing queued retrieval worker:", err)
		}
	}
}

// RunInferenceIngestionReconciliationWorkerHandler reconciles stale processing state against study-service.
func RunInferenceIngestionReconciliationWorkerHandler() {
	inferenceCommandService := InferenceCommandServiceDI()
	interval := inferenceIngestionReconciliationWorkerInterval()
	runInferenceIngestionReconciliationWorker(context.Background(), inferenceCommandService, interval)
}

type inferenceIngestionReconciliationWorker interface {
	ExecuteInferenceIngestionReconciliationWorker(context.Context) error
}

func runInferenceIngestionReconciliationWorker(
	ctx context.Context,
	worker inferenceIngestionReconciliationWorker,
	interval time.Duration,
) {
	log.Printf("[Ingestion reconciliation worker] interval configured minutes=%d", int(interval.Minutes()))
	executeInferenceIngestionReconciliationWorker(ctx, worker, "startup")

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			executeInferenceIngestionReconciliationWorker(ctx, worker, "scheduled")
		}
	}
}

func executeInferenceIngestionReconciliationWorker(
	ctx context.Context,
	worker inferenceIngestionReconciliationWorker,
	trigger string,
) {
	err := worker.ExecuteInferenceIngestionReconciliationWorker(ctx)
	if err == nil || err.Error() == apiError.MissingRecord {
		log.Printf("[Ingestion reconciliation worker] executed processing reconciliation worker trigger=%s", trigger)
		return
	}
	log.Printf("[Ingestion reconciliation worker] error while executing processing reconciliation worker trigger=%s err=%v", trigger, err)
}

func inferenceIngestionRunnerInterval() time.Duration {
	const defaultIntervalMinutes = 1

	value := strings.TrimSpace(os.Getenv("INFERENCE_INGESTION_RUNNER_INTERVAL_MINUTES"))
	if value == "" {
		log.Printf("[Ingestion] INFERENCE_INGESTION_RUNNER_INTERVAL_MINUTES not set, using default minutes=%d", defaultIntervalMinutes)
		return defaultIntervalMinutes * time.Minute
	}

	minutes, err := strconv.Atoi(value)
	if err != nil || minutes <= 0 {
		log.Printf("[Ingestion] invalid INFERENCE_INGESTION_RUNNER_INTERVAL_MINUTES=%q, using default minutes=%d", value, defaultIntervalMinutes)
		return defaultIntervalMinutes * time.Minute
	}

	log.Printf("[Ingestion] using INFERENCE_INGESTION_RUNNER_INTERVAL_MINUTES=%d", minutes)
	return time.Duration(minutes) * time.Minute
}

func inferenceIngestionRetrievalWorkerInterval() time.Duration {
	const defaultIntervalMinutes = 1

	value := strings.TrimSpace(os.Getenv("INFERENCE_INGESTION_RETRIEVAL_WORKER_INTERVAL_MINUTES"))
	if value == "" {
		log.Printf("[Ingestion retrieval worker] INFERENCE_INGESTION_RETRIEVAL_WORKER_INTERVAL_MINUTES not set, using default minutes=%d", defaultIntervalMinutes)
		return defaultIntervalMinutes * time.Minute
	}

	minutes, err := strconv.Atoi(value)
	if err != nil || minutes <= 0 {
		log.Printf("[Ingestion retrieval worker] invalid INFERENCE_INGESTION_RETRIEVAL_WORKER_INTERVAL_MINUTES=%q, using default minutes=%d", value, defaultIntervalMinutes)
		return defaultIntervalMinutes * time.Minute
	}

	log.Printf("[Ingestion retrieval worker] using INFERENCE_INGESTION_RETRIEVAL_WORKER_INTERVAL_MINUTES=%d", minutes)
	return time.Duration(minutes) * time.Minute
}

func inferenceIngestionReconciliationWorkerInterval() time.Duration {
	const defaultIntervalMinutes = 5

	value := strings.TrimSpace(os.Getenv("INFERENCE_INGESTION_RECONCILIATION_INTERVAL_MINUTES"))
	if value == "" {
		log.Printf("[Ingestion reconciliation worker] INFERENCE_INGESTION_RECONCILIATION_INTERVAL_MINUTES not set, using default minutes=%d", defaultIntervalMinutes)
		return defaultIntervalMinutes * time.Minute
	}

	minutes, err := strconv.Atoi(value)
	if err != nil || minutes <= 0 {
		log.Printf("[Ingestion reconciliation worker] invalid INFERENCE_INGESTION_RECONCILIATION_INTERVAL_MINUTES=%q, using default minutes=%d", value, defaultIntervalMinutes)
		return defaultIntervalMinutes * time.Minute
	}

	log.Printf("[Ingestion reconciliation worker] using INFERENCE_INGESTION_RECONCILIATION_INTERVAL_MINUTES=%d", minutes)
	return time.Duration(minutes) * time.Minute
}

// RunOrthancLocalStudiesCacheHandler run orthanc local studies cache handler
func RunOrthancLocalStudiesCacheHandler() {
	orthancCommandService := OrthancCommandServiceDI()

	// run every 1hr
	tick := time.Tick(1 * time.Hour)
	for range tick {
		err := orthancCommandService.ClearLocalStudiesCache(context.TODO())
		if err == nil || err.Error() == apiError.MissingRecord {
			log.Println("[Cache] executed local studies cache purge")
		} else {
			log.Println("[Cache] error while executing local studies cache purge:", err)
		}
	}
}

// RunOrthancModalityRightsHandler restricts the Orthanc modalities to inbound
// C-STORE and C-ECHO at start, then every hour.
func RunOrthancModalityRightsHandler() {
	orthancCommandService := OrthancCommandServiceDI()

	restrict := func() {
		if err := orthancCommandService.RestrictDICOMModalityRights(context.TODO()); err != nil {
			log.Println("[Modalities] error while restricting modality rights:", err)
		}
	}

	restrict()
	tick := time.Tick(1 * time.Hour)
	for range tick {
		restrict()
	}
}

// RunOrthancTenantStudySyncHandler assigns the studies of the shared Orthanc
// to tenants: every cached study once at start (backfill), then each study
// that arrives (C-STORE push, retrieve, direct upload). ORTHANC_TENANT_STUDY_SYNC=false
// turns it off; ORTHANC_TENANT_STUDY_SYNC_SECONDS sets the interval (30 s).
func RunOrthancTenantStudySyncHandler() {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("ORTHANC_TENANT_STUDY_SYNC")), "false") {
		log.Println("[orthanc-tenant-studies] sync disabled")
		return
	}
	interval := 30 * time.Second
	if seconds, err := strconv.Atoi(os.Getenv("ORTHANC_TENANT_STUDY_SYNC_SECONDS")); err == nil && seconds > 0 {
		interval = time.Duration(seconds) * time.Second
	}
	sync := OrthancTenantStudySync()
	log.Printf("[orthanc-tenant-studies] sync every %s default_tenant_set=%t", interval, sync.DefaultTenantID != "")
	sync.Run(context.Background(), interval)
}

// RunOrthancUploadRetentionHandler deletes the studies whose DICOMweb upload
// expired (UPLOAD_RETENTION_DAYS, default 30), once at start then hourly.
// UPLOAD_RETENTION_JOB=false disables it.
func RunOrthancUploadRetentionHandler() {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("UPLOAD_RETENTION_JOB")), "false") {
		log.Println("[study-uploads] retention disabled")
		return
	}
	job := OrthancUploadRetention()
	log.Printf("[study-uploads] retention every %s, uploads kept %s", time.Hour, orthancEntity.UploadRetention())
	job.Run(context.Background(), time.Hour)
}

// RunMedLogWorkerHandler chains the AI usage log (MedLog) outbox and ships it
// to Elasticsearch every 10 seconds, and archives each finished day when
// MEDLOG_ARCHIVE_DIR is set. MEDLOG_WORKER=false disables it.
func RunMedLogWorkerHandler() {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("MEDLOG_WORKER")), "false") {
		log.Println("[medlog] worker disabled")
		return
	}
	worker := MedLogWorker()
	log.Printf("[medlog] worker every 10s, archive %t", worker.Archive != nil)
	worker.Run(context.Background(), 10*time.Second)
}

// RunDeploymentAuditWorkerHandler forwards sealed deployment audit events to
// the independently protected site log every 10 seconds.
// DEPLOYMENT_AUDIT_WORKER=false disables it.
func RunDeploymentAuditWorkerHandler() {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("DEPLOYMENT_AUDIT_WORKER")), "false") {
		log.Println("[deployment-audit] worker disabled")
		return
	}
	worker := DeploymentAuditWorker()
	if worker == nil {
		log.Println("[deployment-audit] worker not configured")
		return
	}
	log.Println("[deployment-audit] worker every 10s")
	worker.Run(context.Background(), 10*time.Second)
}
