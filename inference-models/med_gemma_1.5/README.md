> **Unreleased (the published 1.5.3 does not have it):** nginx waits 300 seconds for a prediction, as long as api-pacs does, instead of the default 60.

> **Version 1.5.3: release packaging only, same code and output as 1.5.2.** Weights are pinned to
> google/medgemma-1.5-4b-it@91850547d9f0b2fdd21aa7c5f4f3d1a8a52c243b and verified by sha256 at build time
> (download_model.py, BuildKit `hf_token` secret); model_info.json carries the release provenance.
> The 1.5.2 re-validation note below still applies (torch 2.13 changed outputs vs 1.0).

> **Version 1.5.2 (torch 2.13.0+cu126): re-validate before re-enabling.**
> 1.5.2 moves torch from 2.6.0 (CUDA 12.4) to 2.13.0 (CUDA 12.6) to close Dependabot security advisories (source-only release; the model is stopped on MHI and not deployed).
> The generated text changed with this torch version. Parity versus 1.5.1 on 12 chest X-ray inputs (2 studies x 6 variants, greedy decoding):
> only **1 of 12** generated reports was identical; teacher-forced over 2,728 tokens the top token changed on 1.10% (max probability difference 0.115, mean 0.0063);
> one mirrored input gained a cardiomegaly finding. torch 2.10.0+cu126 gives the same logits as 2.13.0, so the drift comes from the CUDA 12.4 -> 12.6 libraries.
> The 1.5.1 image was deterministic (12/12 identical on repeat). **Re-validate the outputs clinically before the model is re-enabled.**

Important: Models are stored on huggingface, please refer to [pacs-ai-examples](https://huggingface.co/heartwise/pacs-ai-examples).

To build the docker image and push it to the docker hub, run the following command:

```
docker build --secret id=hf_token,src=./hf_token.txt -t heartwisehub/medgemma_1.5:1.0 .
docker push heartwisehub/medgemma_1.5:1.0
```

To run the docker image locally for testing, run the following command:
```
docker run -p 8000:8000 heartwisehub/medgemma_1.5:1.0
```

If you want to add GPU support, run the following command:
```
docker run -p 8000:8000 --gpus all heartwisehub/medgemma_1.5:1.0
```

To run the docker image locally for debugging with the pacs network, run the following command and then you can attach to the container and debug it:
```
docker run -it --network pacs-net --gpus all --entrypoint /bin/bash heartwisehub/medgemma_1.5:1.0
```