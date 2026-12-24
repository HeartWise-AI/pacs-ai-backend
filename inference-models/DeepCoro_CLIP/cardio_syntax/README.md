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

## Changelog

- 1.1.3: nginx waits 300 seconds for a prediction, as long as api-pacs and study-service do, instead of the default 60. A
  large study that took longer was answered 504 while the model was still computing. No change to weights,
  preprocessing, predictions, thresholds or reports.
- 1.1.2: security patch: PyTorch 2.13.0 (CUDA 12.6 build), torchvision 0.28.0, closing the open Dependabot PyTorch advisories (incl. critical GHSA-53q9-r3pm-6pq6 and high GHSA-63cw-57p8-fm3p). Unpinned Python dependencies are now pinned to the versions of the previous image. Same weights, preprocessing, thresholds and report; predictions checked against the previous image on synthetic and real XA studies.

## License

Copyright (c) 2024-2026 HeartWise-AI. The code of this folder and the model weights are licensed under
[CC BY-NC 4.0](../../../LICENSES/CC-BY-NC-4.0.txt): non-commercial use with attribution. Commercial use requires written
permission from HeartWise-AI. How to attribute, earlier versions and third-party parts: [NOTICE.md](../../../NOTICE.md).
