> **Deprecated since 2026-12-30: use [DeepCORO-SYNTAX](../../DeepCORO-SYNTAX/README.md).**
> CardioSyntax (this folder, `DeepCoro_CLIP/cardio_syntax`) is kept so that results already stored stay readable. Do not deploy it on a new
> site, do not link it to an ingestion job and do not publish a new image. `scripts/release-model.py` and
> `scripts/deploy-model.sh` refuse it unless `--allow-deprecated` is given, `--all` skips it, and the "Publish inference
> model image" workflow refuses it. DeepCORO-SYNTAX is another model: its scores are not those of CardioSyntax.
> `data/model_info.json` carries the `deprecated` entry. A site that still runs it stops offering it with `RETIRED_MODELS`.

Important: Models are stored on huggingface, please refer to [pacs-ai-examples](https://huggingface.co/heartwise/pacs-ai-examples).

To build the docker image and push it to the docker hub, run the following command:

```
docker build --secret id=hf_token,src=./hf_token.txt -t heartwisehub/pacs-ai-deepcoro-clip_cardiosyntax:1.0 .
docker push heartwisehub/pacs-ai-deepcoro-clip_cardiosyntax:1.0
```

To run the docker image locally for testing, run the following command:
```
docker run -p 8000:8000 heartwisehub/pacs-ai-deepcoro-clip_cardiosyntax:1.0
```

If you want to add GPU support, run the following command:
```
docker run -p 8000:8000 --gpus all heartwisehub/pacs-ai-deepcoro-clip_cardiosyntax:1.0
```

To run the docker image locally for debugging with the pacs network, run the following command and then you can attach to the container and debug it:
```
docker run -it --network pacs-net --gpus all --entrypoint /bin/bash heartwisehub/pacs-ai-deepcoro-clip_cardiosyntax:1.0
```

## Container log and error answers

The log has counts, shapes and the type and place of an error or a warning, never its text, a DICOM value, a UID or a part of the
request. `utils/private_log.py` does this for the whole process, libraries included; the access log has the method, the known
route and the status.
An error answer has a fixed message, the type of the error and an `errorCode`: `PROCESSING_ERROR`, `MODEL_ERROR`,
`UNSUPPORTED_OUTPUT_MODE`, or 422 `INVALID_REQUEST` for a request of another shape. `tests/test_private_logs.py` and
`../../tests/private_log_suite.py` (shared with the other models that use it) run every path with invented identifiers, also in a served
process, and look for them in both.

## Changelog

- Deprecated 2026-12-30 in favour of DeepCORO-SYNTAX (`deprecated` in `data/model_info.json`); the version stays 1.1.4 and no image of it is published.
- 1.1.4: privacy fix. Datasets, UIDs, series and instance numbers, DICOM values and error texts are no longer printed in the container
  log, and an error answer no longer carries the text of the error or a part of the request. An unsupported output mode is answered 400
  (500 before). HTML mode skips an instance it cannot read, as JSON mode does (500 for the whole study before). `docs/openapi.json`
  described CathEF; it describes this model. A failed inference answers 500 `PROCESSING_ERROR`: 1.1.3
  answered 200 with "Error in ..." as a result to show, or in HTML mode "No video could be extracted". study-service records a failed run after
  three attempts. A study without a readable video answers 200 with "No video could be extracted ...", `presentable: false`, as in
  DeepCoro_CLIP generic. The JSON result of a prediction is the one 1.1.3 writes, byte for byte; weights, preprocessing, thresholds and report are unchanged. No
  `provenance.sameOutputsAs`: the log lines are inside functions of `logic.py` that use the network, which that check does not accept.
- 1.1.3: nginx waits 300 seconds for a prediction, as long as api-pacs and study-service do, instead of the default 60. A
  large study that took longer was answered 504 while the model was still computing. No change to weights,
  preprocessing, predictions, thresholds or reports.
- 1.1.2: security patch: PyTorch 2.13.0 (CUDA 12.6 build), torchvision 0.28.0, closing the open Dependabot PyTorch advisories (incl. critical GHSA-53q9-r3pm-6pq6 and high GHSA-63cw-57p8-fm3p). Unpinned Python dependencies are now pinned to the versions of the previous image. Same weights, preprocessing, thresholds and report; predictions checked against the previous image on synthetic and real XA studies.

## License

Copyright (c) 2024-2026 HeartWise-AI. The code of this folder and the model weights are licensed under
[CC BY-NC 4.0](../../../LICENSES/CC-BY-NC-4.0.txt): non-commercial use with attribution. Commercial use requires written
permission from HeartWise-AI. How to attribute, earlier versions and third-party parts: [NOTICE.md](../../../NOTICE.md).
