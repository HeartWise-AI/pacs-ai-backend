Important: Models are stored on huggingface, please refer to [pacs-ai-examples](https://huggingface.co/heartwise/pacs-ai-examples).

To build the docker image and push it to the docker hub, run the following command:

```
docker build --secret id=hf_token,src=./hf_token.txt -t heartwisehub/pacs-ai-deeprv:1.0 .
docker push heartwisehub/pacs-ai-deeprv:1.0
```

To run the docker image locally for testing, run the following command:
```
docker run -p 8000:8000 heartwisehub/pacs-ai-deeprv:1.0
```

If you want to add GPU support, run the following command:
```
docker run -p 8000:8000 --gpus all heartwisehub/pacs-ai-deeprv:1.0
```

To run the docker image locally for debugging with the pacs network, run the following command and then you can attach to the container and debug it:
```
docker run -it --network pacs-net --gpus all --entrypoint /bin/bash heartwisehub/pacs-ai-deeprv:1.0
```

## Changelog

- Unreleased: nginx waits 300 seconds for a prediction, as long as api-pacs does, instead of the default 60.
- 1.0.5: security patch: the pytorchvideo hub repository is checked out at commit `7da857b418b0e05fc4005907038695b247219b3a` (the revision the procedure view classifier pins) instead of the upstream default branch, and model load refuses any other checkout before `torch.hub.load` imports it. The build no longer imports the checkout, and `x3d_m` is built without the Kinetics `X3D_M.pyth` download, whose tensors the DeepRV checkpoint replaces entirely. Same weights, preprocessing, thresholds and report; images built before 1.0.5 fail to load and must be rebuilt.
- 1.0.4: the abnormal-RV threshold is 0.1, as stated on the model card (`models/class_mapping.json` said 0.5, so 1.0.0-1.0.3 called abnormal at 0.5). Same weights and preprocessing; more studies are called abnormal. A test now checks that the served threshold matches the card.
- 1.0.3: security patch: DICOM objects are refused before their pixel data is decoded when they declare frames larger than 1024 x 1024, more than 512 frames, more than 256 MiB of decoded pixels, RLE data that cannot expand to the declared size, or JPEG / JPEG 2000 frames above 2 megapixels. pydicom 3.0.2 (the latest release) otherwise allocates the declared size from a small compressed file. Same weights, preprocessing, thresholds and report for accepted studies.
- 1.0.2: security patch: PyTorch 2.13.0 (CUDA 12.6 build), torchvision 0.28.0, closing the open Dependabot PyTorch advisories (incl. critical GHSA-53q9-r3pm-6pq6 and high GHSA-63cw-57p8-fm3p). Unpinned Python dependencies are now pinned to the versions of the previous image. Same weights, preprocessing, thresholds and report; predictions checked against the previous image on synthetic and real XA studies.

## License

Copyright (c) 2024-2026 HeartWise-AI. The code of this folder is licensed under
[CC BY-NC 4.0](../../LICENSES/CC-BY-NC-4.0.txt): non-commercial use with attribution. Commercial use requires written
permission from HeartWise-AI. How to attribute, earlier versions and third-party parts: [NOTICE.md](../../NOTICE.md).

The weights ([heartwise/DeepRV_x3d](https://huggingface.co/heartwise/DeepRV_x3d)) are published under the Apache License
2.0 and stay under it.
