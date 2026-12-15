"""Release contract of the MedGemma 2 containers: manifest, provenance, pinned downloader and image map.

The same file is used by med_gemma_2_4b and med_gemma_2_26b; EXPECTED holds the per-folder values.
"""
import importlib.util
import json
import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
REPOSITORY_ROOT = ROOT.parents[1]
sys.path.insert(0, str(ROOT))

EXPECTED = {
    "med_gemma_2_4b": {
        "modelId": "MedGemma_2_4B",
        "imageRepository": "heartwisehub/medgemma_2_4b",
        "modelRepository": "google/medgemma-2-E4B-it",
        "modelRevision": "394ee9f08c07a240872abc64a7b63e0bb8cbc13b",
        "weightsPath": "model.safetensors",
        "weightsSha256": "f6e91c28d320047ccdb62d5a066671ef66bf7674736671aa61d80899a900d291",
        "shards": [],
    },
    "med_gemma_2_26b": {
        "modelId": "MedGemma_2_26B",
        "imageRepository": "heartwisehub/medgemma_2_26b",
        "modelRepository": "google/medgemma-2-26B-A4B-it",
        "modelRevision": "7b3cfd24a9016d61812993108993b225c840f38e",
        "weightsPath": "model-00001-of-00002.safetensors",
        "weightsSha256": "8f584873ccc417950d8bb52d500d6164ceffbf987ccebb0de133f267ba5b7bb2",
        "shards": ["model-00002-of-00002.safetensors", "model.safetensors.index.json"],
    },
}[ROOT.name]
SHA256 = re.compile(r"^[0-9a-f]{64}$")


def manifest() -> dict:
    return json.loads((ROOT / "data" / "model_info.json").read_text(encoding="utf-8"))


def downloader():
    spec = importlib.util.spec_from_file_location(f"{ROOT.name}_download_model", ROOT / "download_model.py")
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def test_manifest_identifies_a_new_model_version():
    info = manifest()
    assert info["modelId"] == info["modelName"] == EXPECTED["modelId"]
    assert info["version"] == "2.0.1"
    assert info["supportedDicomModalities"] == ["DX", "CR"]
    assert info["supportedAdditionalMetadata"] == []
    assert info["supportedOutputModes"] == ["HTML", "JSON"]


def test_resources_are_declared_for_one_gpu():
    resources = manifest()["resources"]
    assert resources["gpuRequired"] is True
    assert resources["maxConcurrentInferences"] == 1
    assert 0 < resources["residentMemoryMiB"] <= resources["peakMemoryMiB"]


def test_provenance_matches_the_pinned_downloader():
    provenance = manifest()["provenance"]
    module = downloader()
    assert provenance == {
        "sourceRepository": "HeartWise-AI/pacs-ai-backend",
        "sourceRevision": None,
        "modelRepository": EXPECTED["modelRepository"],
        "modelRevision": EXPECTED["modelRevision"],
        "weightsPath": EXPECTED["weightsPath"],
        "weightsSha256": EXPECTED["weightsSha256"],
    }
    assert module.EXPECTED_REPOSITORY == provenance["modelRepository"]
    assert module.EXPECTED_REVISION == provenance["modelRevision"]
    assert module.EXPECTED_WEIGHTS_PATH == provenance["weightsPath"]


def test_downloader_pins_every_file_from_pretrained_reads():
    companions = downloader().COMPANION_FILES
    required = {
        "config.json",
        "generation_config.json",
        "processor_config.json",
        "chat_template.jinja",
        "tokenizer.json",
        "tokenizer_config.json",
        *EXPECTED["shards"],
    }
    assert required <= set(companions)
    assert EXPECTED["weightsPath"] not in companions
    assert all(SHA256.match(value) for value in companions.values())


def test_downloader_refuses_other_artifacts(tmp_path):
    module = downloader()
    try:
        module.download_model(EXPECTED["modelRepository"], "0" * 40, EXPECTED["weightsPath"],
                              EXPECTED["weightsSha256"], tmp_path)
    except ValueError:
        pass
    else:
        raise AssertionError("an unpinned revision was accepted")


def test_image_repository_is_approved():
    mapping = json.loads((REPOSITORY_ROOT / ".github" / "model-image-repositories.json").read_text())
    assert mapping["repositories"][f"inference-models/{ROOT.name}"] == EXPECTED["imageRepository"]


def test_dockerfile_has_no_remote_installer_script():
    dockerfile = (ROOT / "Dockerfile").read_text(encoding="utf-8")
    assert "| bash" not in dockerfile and "| sh" not in dockerfile
    assert "--mount=type=secret,id=hf_token" in dockerfile
