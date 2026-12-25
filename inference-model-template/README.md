# PACS.AI Inference Model Template

## Sequence Diagram

```mermaid
    sequenceDiagram
        box LightYellow PACS.AI
            participant A as PACS.AI Viewer
            participant B as Main API (Go)
        end

        box Docker Inference Containers
            participant C as Inference Model A
            participant D as Inference Model B
        end

        A->>B: Admin whitelists a Docker image via Admin Docker Inference page
        B->>C: Pull image and start new Docker Container
        B-->>D: Pull another image and start new Docker Container
        C->>B: Replies container status
        D-->>B: Replies container status
        B->>C: Manage container operations via Docker Remote API
        B-->>D: Manage container operations via Docker Remote API
        B->>A: List available Docker Inference Models
        A-->>B: User send inference request for Inference A
        B-->>C: Forwards request to Inference A
        C-->>B: Replies with inference result
        B-->>A: Forwards inference result
        A-->>A: Displays inference result
```

## OpenAPI Specification

The API interface is defined in `docs/openapi.json`, an OpenAPI specification file and should be implemented by the Inference Model. It serves six endpoints:

- `POST /inference/predict`: Perform inference
- `GET /inference/model-info`: Get model information
- `GET /inference/model-facts`: Get model facts
- `GET /inference/model/runtime`: Get the current model residency and activity state
- `POST /inference/model/load`: Load model weights into memory
- `POST /inference/model/unload`: Unload model weights and restart the supervised API process

The three `/inference/model/*` routes answer 401 unless the request carries
`Authorization: Bearer <PACS_AI_MODEL_CONTROL_TOKEN>`. api-pacs puts a distinct random token in each
model container's environment when it creates it, and presents it on lifecycle calls. A container
started without the variable refuses every lifecycle call.

User should populate the `data` directory with model info and facts.

New production images should add complete immutable provenance to `data/model_info.json` using the
[repository provenance contract](../docs/model-provenance-contract.md). Legacy manifests may omit the
field during migration, but partial provenance and mutable revisions are rejected.

Official images are built only after merge through the
[reproducible model release workflow](../docs/model-image-release.md). The workflow stamps the exact source
commit, verifies the checkpoint, compares OCI labels with `/inference/model-info`, pushes the versioned
image, and records its immutable registry digest. A local Dockerfile or `latest` tag is never release
identity.

After starting the Docker container, user should be able to interact with the Inference API docs at `http://<host>/docs`.

The endpoints are also documented for the payloads and responses they accept and return, as well as examples.

### POST /inference/predict

```bash
Request:
curl --request POST \
  --url http://localhost:8000/inference/predict \
  --header 'Accept: application/json' \
  --header 'Content-Type: application/json' \
  --data '{
      "seriesInstanceImages": { <---------------------------------- key for series instance images, not passed when using seriesInstanceMetadata
      "1": { <---------------------------------- series number
        "1": "AAAAAAAAAAAAAAAAAAAAAAAAAA....", <---------------------------------- instance number and base64 encoded image
        "2": "AAAAAAAAAAAAAAAAAAAAAAAAAA...."
      }
    },
    "seriesInstanceMetadata": { <---------------------------------- key for series instance metadata, not passed when using seriesInstanceImages
      "1": { <---------------------------------- series number
        "1": { <---------------------------------- instance number
          "00080005": {
            "Value": [
              "ISO_IR 192"
            ],
            "vr": "CS"
          },
          "00080016": {
            "Value": [
              "1.2.840.10008.5.1.4.1.1.2"
            ],
            "vr": "UI"
          },
          "00080018": {
            "Value": [
              "1.3.6.1.4.1.14519.5.2.1.5168.2407.260001599723611356442901090775"
            ],
            "vr": "UI"
          }
        },
        "2": {
          "00080005": {
            "Value": [
              "ISO_IR 192"
            ],
            "vr": "CS"
          },
          "00080016": {
            "Value": [
              "1.2.840.10008.5.1.4.1.1.2"
            ],
            "vr": "UI"
          },
          "00080018": {
            "Value": [
              "1.3.6.1.4.1.14519.5.2.1.5168.2407.260001599723611356442901090775"
            ],
            "vr": "UI"
          }
        }
      }
    },
    "additionalMetadata": {
      "smoker": "true"
    },
    "outputMode": "WEB_APP"
  }'
```

```bash
Response:
{
  "success": true,
  "message": "Prediction successful",
  "data": {
    "webappPath": "/app/viewer/",
    "webappDataBase64": "base64 encoded webapp data..."
   }
}
```

### GET /inference/model-info

```bash
Request:s
curl --request GET \
  --url http://localhost:8000/inference/model-info \
  --header 'Accept: application/json'
```

```bash
Response:
{
  "success": true,
  "message": "Operation successful",
  "data": [
    {
      "modelName": "cathef",
      "version": "0.8.0",
      "dicomTargetLevel": "SERIES",
      "dicomUploadMin": 1,
      "dicomUploadMax": 5,
      "supportedDicomModalities": [
        "XA"
      ],
      "supportedDicomTags": [
        "00200011",
        "00080018"
      ],
      "supportedAdditionalMetadata": [
        {
          "id": "smoking",
          "name": "Smoking",
          "type": "boolean",
          "required": true
        }
      ],
      "supportedOutputModes": [
        "JSON"
      ]
    }
  ]
}
```

### GET /inference/model-facts

```bash
curl --request GET \
  --url http://localhost:8000/inference/model-facts \
  --header 'Accept: application/json'
```

```bash
Response:
{
  "success": true,
  "message": "Model facts retrieved successfully",
  "data": {
    "en": {
      "Changelogs": {
        "1.0.0": "2023-03-01: Initial release"
      },
      "Mechanism": {
        "Input_data_source": "Left coronary angiogram videos",
        "Input_data_type": "Video data",
        "Model_type": "X3D architecture",
        "Outcome": "Prediction of LVEF from left coronary angiograms",
        "Output": "Continuous LVEF percentage value",
        "Target_population": "Adult patients aged ≥18 years who received a coronary angiogram and transthoracic echocardiogram (TTE)",
        "Time_of_prediction": "N/A",
        "Training_data_location_and_time-period": "University of California, San Francisco (UCSF), Dec 12, 2012, to Dec 31, 2019"
      },
      "Other_information": {
        "Clinical_impact_evaluation": "N/A",
        "Clinical_trial": "LVEF Prediction During ACS Using AI Algorithm Applied on Coronary Angiogram Videos (CathEF) - NCT05317286",
        "Clinical_trial_URL": "https://www.clinicaltrials.gov/ct2/show/NCT05317286",
        "Contact_info": "robert.avram.md@gmail.com",
        "Github": "N/A",
        "Outcome_definition": "LVEF",
        "Related_model": "CathAI",
        "Scientific_publication": "N/A"
      },
      "Other_results": {
        "GradCAM": "GradCAM consistently highlighted epicardial LCA vessel segments and septal perforators predominantly during systole as the strongest predictors of low-LVEF."
      },
      "Summary": {
        "Approval_date": "2023-04-17",
        "Description": "CathEF is a video-based deep neural network (DNN) designed to predict left ventricular ejection fraction (LVEF) from left coronary angiograms.",
        "Developed_by": "Dr. Avram, Dr. Tison and Dr. Olgin",
        "Development_period": "2020-01-01 to 2023-04-17",
        "Last_update": "2023-04-17",
        "License_date": "2023-03-01",
        "Licensed_to": "Montreal Heart Institute",
        "Name": "CathEF",
        "Version": "1.0"
      },
      "Uses_and_directions": {
        "Appropriate_decision_and_support": "N/A",
        "Before_using_this_model": "Make sure you have at least three views available to input into the model (RAO Caudal, AP Cranial and LAO Cranial are the best)",
        "Benefits": "Estimation of LVEF from standard LCA angiogram videos without additional",
        "General_use": "CathEF is an automated estimation of LVEF from standard coronary angiogram videos. It can be used to provide real-time, dynamic assessment of cardiac function during coronary angiography without additional equipment or procedures. It is especially useful for patients with acute coronary syndrome or those at increased risk of contrast-induced nephropathy.",
        "Safety_and_efficacy_evaluation": "N/A",
        "Target_population_and_use_case": "Adult patients aged ≥18 years who received a coronary angiogram of the left coronmary angiography."
      },
      "Validation_and_performance": [
        {
          "UCSF_test_dataset": {
            "AUC_ROC_LVEF_40": 0.911,
            "AUC_ROC_LVEF_50": 0.879,
            "ICC_continuous_LVEF": 0.77,
            "MAE_continuous_LVEF": 8.5,
            "Pearson_correlation_continuous_LVEF": 0.71,
            "Sensitivity_LVEF_40": 83.9,
            "Specificity_LVEF_40": 81.3
          },
          "UOHI_external_validation": {
            "AUC_ROC_LVEF_40": 0.906,
            "AUC_ROC_LVEF_50": "N/A",
            "ICC_continuous_LVEF": 0.62,
            "MAE_continuous_LVEF": 7,
            "Pearson_correlation_continuous_LVEF": 0.72,
            "Sensitivity_LVEF_40": 77.9,
            "Specificity_LVEF_40": 88.6
          }
        },
        {
          "UCSF_study_cohort": {
            "Female_percentage": 35,
            "LVEF_over_40_percentage": 82.2,
            "LVEF_under_40_percentage": 17.7,
            "Mean_age": "64.3±13.3",
            "Number_of_angiograms": 3960,
            "Number_of_patients": 3404
          },
          "UOHI_external_validation_cohort": {
            "Female_percentage": 33,
            "LVEF_over_40_percentage": 76.3,
            "LVEF_under_40_percentage": 16.8,
            "Mean_age": "68.6±13.3",
            "Number_of_angiograms": 776,
            "Number_of_patients": 744
          }
        }
      ],
      "Warnings_and_limitations": {
        "Clinical_rationale": "CathEF has not been validated for use with right coronary angiograms.",
        "Discontinue_use_if": "N/A",
        "Generalizability": "The model's generalizability to other healthcare institutions and populations requires further validation.",
        "Inappropriate_decision_support": "CathEF performance may be affected by administration of contrast during angiography, which can temporarily depress LVEF.",
        "Inappropriate_settings": "The model has not been tested on patients with atrial fibrillation, congenital heart disease, or prior cardiac surgery.",
        "Risks": "CathEF's performance may be less accurate at extreme LVEF values."
      }
    }
  }
}
```

The model version should be defined in the `data/model_info.json` and `data/model_facts.json` files. Both data are served by the API with the former used for the viewer display and the latter used to show the model facts following a common convention for AI models.

> And of course, the Docker image tag should match the model version during releases.

## Model Lifecycle

Every inference image exposes the same lifecycle contract. Runtime responses contain one of `UNLOADED`, `LOADING`, `READY`, `BUSY`, `EVICTING`, or `ERROR`, together with the loaded flag, active request count, and last successful-use time.

Loading and prediction share the semaphore configured by `resources.maxConcurrentInferences`. Unload waits for the current inference to finish before releasing model resources. Because the inference API is supervised with automatic restart, a successful unload terminates only the API process after sending its response; Nginx and the Docker container remain available while Supervisor starts a clean, unloaded API process.

Only prediction and explicit load calls count as model activity. Documentation, health, model metadata, and runtime-status requests do not extend model residency. The existing per-image inactivity watchdog remains available until the central model manager takes ownership of idle eviction.

## Container Log and Error Answers

`main.py` imports `utils/private_log.py` before any library and calls `install_private_errors(app)`: errors, warnings and log records are
written with their type and place, without their text, which can repeat a DICOM value, and an error answer has a fixed message. Write the
log of the model with `print`, print an exception with `error_kind(e)`, and keep `@without_error_text` on `load_model` and `stop_model`. Do
not catch an inference error to return it as a result. For the tests, see `inference-models/tests/private_log_suite.py`.

## Access and Ports

Inference Model exposes port `80` served by a reverse proxy (Nginx for this example). See `nginx.conf` for the configuration.

Keep `proxy_read_timeout` and `proxy_send_timeout` at 300 seconds or more in every proxied location: api-pacs waits that long for a prediction, and the default of nginx is 60. A contract test checks it.

By default, the `/api` path prefix is reserved for the API service served in port `8000`.

When serving a web app (during a WEBAPP output mode), the `/app` path prefix can be configured and used (recommended port range to use: `7000` to `7999`).

> Important: When launching this Docker container, it must be connected to the same network as the PACS.AI API service.

## Output Modes

The Inference Model supports the following output modes:

- `JSON`: Return a JSON object that can be used to display the result in a PACS.AI Viewer web.
- `OHIF_ANNOTATIONS`: Return a JSON object that can be used to display annotations on the PACS.AI OHIF viewer.
- `HTML`: Return an HTML page that can be used to display the result.
- `WEB_APP`: Return a web app that can be used to display the result.
- `PDF`: Return a PDF file that can be used to display the result.

The client can know the supported output modes from the `supportedOutputModes` field in the `GET /model-info` endpoint response.

## Changelog

- Unreleased: nginx waits 300 seconds for a prediction, as long as api-pacs does, instead of the default 60. A model copied from an older template needs the two `proxy_*_timeout` lines.
