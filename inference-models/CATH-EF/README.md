> **Deprecated since 2026-12-29: use [CathEF-CLIP](../CathEF-CLIP/README.md).**
> CathEF (this folder, `CATH-EF`) is kept so that results already stored stay readable. Do not deploy it on a new
> site, do not link it to an ingestion job and do not publish a new image. `scripts/deploy-model.sh` refuses it unless
> `--allow-deprecated` is given, and `--all` skips it. `scripts/release-model.py` and the "Publish inference model
> image" workflow do not publish it at all: it is deprecated and it has no `provenance`. CathEF-CLIP is another model
> (other architecture, one LVEF for the study): its numbers are not those of CathEF. `data/model_info.json` carries the
> `deprecated` entry.

The commands below are kept for the record of how the legacy image was built. They are not to be used for a new image.

To build the docker image and push it to the docker hub, run the following command:

```
docker build -t heartwisehub/cath-ef:1.6 .
docker push heartwisehub/cath-ef:1.6
```

To run the docker image locally for testing, run the following command:
```
docker run -p 8000:8000 heartwisehub/cath-ef:1.6
```

If you want to add GPU support, run the following command:
```
docker run -p 8000:8000 --gpus all heartwisehub/cath-ef:1.6
```

To run the docker image locally for debugging with the pacs network, run the following command and then you can attach to the container and debug it:
```
docker run -it --network pacs-net --gpus all --entrypoint /bin/bash heartwisehub/cath-ef:1.6
```

## Changelog

- Deprecated 2026-12-29 in favour of CathEF-CLIP (`deprecated` in `data/model_info.json`); the version stays 1.6.4 and no image of it is published.
- 1.6.4: model facts and nginx timeout (owner's decision, 2026-12-29). `input_requirements.partial_exam`: on an exam
  that is still arriving, PACS-AI may start the model once 2 left coronary series are fully stored, instead of waiting
  for the whole exam (the model keeps left coronary runs only for the LVEF). nginx waits 300 seconds for a prediction,
  as long as api-pacs does, instead of the default 60. The facts and the API example now give the version of the
  release. The model reads its inputs as before. Same weights, thresholds, predictions and report as 1.6.3.
- 1.6.3: security patch: PyTorch 2.13.0 (CUDA 12.6 build), torchvision 0.28.0, closing the open Dependabot PyTorch advisories (incl. critical GHSA-53q9-r3pm-6pq6 and high GHSA-63cw-57p8-fm3p). Unpinned Python dependencies are now pinned to the versions of the previous image. Same weights, preprocessing, thresholds and report; predictions checked against the previous image on synthetic and real XA studies.
