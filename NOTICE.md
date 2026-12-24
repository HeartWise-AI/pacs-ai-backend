# License notice

This repository holds parts under different licenses. The root [LICENSE](LICENSE) (GNU GPL v3) applies to everything
that is not listed below.

## HeartWise models and documentation: CC BY-NC 4.0

Copyright (c) 2024-2026 HeartWise-AI. Licensed under the Creative Commons Attribution-NonCommercial 4.0 International
license (SPDX `CC-BY-NC-4.0`), full text in [LICENSES/CC-BY-NC-4.0.txt](LICENSES/CC-BY-NC-4.0.txt).

| Part | Exceptions |
| --- | --- |
| `inference-models/CathEF-CLIP` | |
| `inference-models/DeepCORO-CTO` | |
| `inference-models/DeepCORO-JEPA` | `models/deepcoro_model/echojepa_src/`: MIT, Meta Platforms, Inc. |
| `inference-models/DeepCORO-MACE` | |
| `inference-models/DeepCORO-SCAD` | |
| `inference-models/DeepCORO-SYNTAX` | |
| `inference-models/DeepCoro_CLIP/cardio_syntax` | |
| `inference-models/DeepCoro_CLIP/generic` | VasoVision run-filter weights: MIT |
| `inference-models/DeepCoro_CLIP/procedure_view_classifier` | `models/echojepa_vit.py`: MIT, Meta Platforms, Inc. (`models/ECHOJEPA_LICENSE`) |
| `inference-models/DeepRV` | weights (`heartwise/DeepRV_x3d`): Apache License 2.0 |
| `inference-models/DeepRV-CLIP` | |
| Markdown files in `docs/` | |

For the model folders this covers the HeartWise code and the HeartWise weights that the container downloads. Helper
files that also exist in `inference-model-template/` stay available under the GPL v3 there.

- **Attribution:** credit "PACS-AI, HeartWise-AI" and the name of the model, link to
  <https://github.com/HeartWise-AI/pacs-ai-backend> and to the license, and say whether you changed anything. In
  publications, please also cite the PACS-AI paper.
- **Non-commercial use only**, such as research. Commercial use requires written permission from HeartWise-AI:
  <hello@heartwise.ai>.
- **Earlier versions:** everything published before this change (tag `v1.2.2` and earlier, and the commits up to this
  change) remains available under the GNU GPL v3.

## Models of other authors

HeartWise does not relicense these; their authors' terms apply to their code and weights.

| Folder | Terms |
| --- | --- |
| `inference-models/PanEcho` | CarDS-Yale/PanEcho: code AGPL-3.0, weights CC BY-NC-SA 4.0. Its view classifier comes from EchoPrime |
| `inference-models/ECHO-PRIME` | echonet/EchoPrime: Academic Software License, Cedars-Sinai Medical Center |
| `inference-models/EchoAlign` | EchoAlign authors: CC BY-NC 4.0 (`models/echoalign/LICENSE`, `NOTICE`) |
| `inference-models/med_gemma_*` | Google: Health AI Developer Foundations Terms of Use |
| `inference-models/TotalSegmentator` | wasserth/TotalSegmentator: Apache License 2.0 |
| `inference-models/DeepECG-CLIP-DINOv3` | weights derived from Meta DINOv3: DINOv3 License |
| `inference-models/BrainGPT_v1` | built on Otter and OpenFlamingo (MIT), with MosaicML and Hugging Face files (Apache License 2.0) |

Packages installed by the containers keep their own licenses.
