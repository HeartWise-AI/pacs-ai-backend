"""The path of a stored result to its report: predict -> study-service -> api-pacs -> /inference/render-report.

study-service adds top-level keys to the result a model wrote, api-pacs removes some of them, and the model
must accept what is left. The keys are listed in inference-models/tests/report_chain/platform_result_keys.json.
`sent_to_model` repeats the api-pacs filter (withoutInputQC in render_report.go); both are held to the same
cases by test_report_chain.py and report_chain_test.go. Standard library only.
"""

from __future__ import annotations

import base64
import binascii
import copy
import json
import re
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any

REPOSITORY_ROOT = Path(__file__).resolve().parents[1]
MODEL_ROOT = REPOSITORY_ROOT / "inference-models"
PLATFORM_KEYS_PATH = MODEL_ROOT / "tests" / "report_chain" / "platform_result_keys.json"
REPORT_ENDPOINT = "/inference/render-report"
REPORT_ROUTE_PATTERN = re.compile(r"""@app\.post\(\s*["']/inference/render-report["']""")
GIT_REVISION_PATTERN = re.compile(r"[0-9a-f]{40}")
SHA256_PATTERN = re.compile(r"[0-9a-f]{64}")


class ReportChainError(RuntimeError):
    """A stored result of this model would not reach its report."""


def contract() -> dict[str, Any]:
    return json.loads(PLATFORM_KEYS_PATH.read_text(encoding="utf-8"))


def has_report_endpoint(directory: Path) -> bool:
    main = directory / "main.py"
    return main.is_file() and REPORT_ROUTE_PATTERN.search(main.read_text(encoding="utf-8")) is not None


def report_models(root: Path = MODEL_ROOT) -> list[Path]:
    """Every model directory whose main.py serves /inference/render-report."""
    return sorted(path.parent for path in root.rglob("main.py") if has_report_endpoint(path.parent))


def example_result(directory: Path) -> dict[str, Any]:
    """The stored result documented as the render-report request example in the model's docs/openapi.json."""
    where = f"{directory.name}/docs/openapi.json"
    try:
        document = json.loads((directory / "docs" / "openapi.json").read_text(encoding="utf-8"))
        content = document["paths"][REPORT_ENDPOINT]["post"]["requestBody"]["content"]["application/json"]
        result = content["example"]["result"]
    except (OSError, ValueError, KeyError, TypeError) as exc:
        raise ReportChainError(
            f"{where} has no example request for POST {REPORT_ENDPOINT} "
            '({"result": <data of a JSON-mode predict response>})'
        ) from exc
    if not isinstance(result, dict) or not result.get("predictions"):
        raise ReportChainError(f"{where}: the {REPORT_ENDPOINT} example result has no predictions")
    return result


def documented_prediction(directory: Path) -> dict[str, Any] | None:
    """The JSON-mode answer documented for predict in docs/openapi.json, when there is one with predictions."""
    document = json.loads((directory / "docs" / "openapi.json").read_text(encoding="utf-8"))
    try:
        content = document["paths"]["/inference/predict"]["post"]["responses"]["200"]["content"]["application/json"]
        result = content["examples"]["JSON"]["value"]["data"]
    except (KeyError, TypeError):
        return None
    return result if isinstance(result, dict) and result.get("predictions") else None


def as_stored(result: dict[str, Any], model_name: str) -> dict[str, Any]:
    """The result as study-service stores it: with every key the platform can add for this model."""
    stored = copy.deepcopy(result)
    for entry in contract()["keys"]:
        if "*" in entry["models"] or model_name in entry["models"]:
            stored[entry["key"]] = copy.deepcopy(entry["example"])
    return stored


def sent_to_model(stored: dict[str, Any]) -> dict[str, Any]:
    """What api-pacs sends to the model for this stored result."""
    sent = dict(stored)
    for entry in contract()["keys"]:
        value = sent.get(entry["key"])
        if entry["apiPacs"] != "removed" or not isinstance(value, dict):
            continue
        schema = value.get("schema")
        if isinstance(schema, str) and schema.startswith(entry["schemaPrefix"]):
            del sent[entry["key"]]
    return sent


# -- checks of a served model -----------------------------------------------------------------------------------


def _request(url: str, payload: dict[str, Any] | None = None) -> tuple[int, dict[str, Any]]:
    body = None if payload is None else json.dumps(payload).encode("utf-8")
    request = urllib.request.Request(url, data=body, headers={"Content-Type": "application/json"})
    # No proxy: the address is a container on this host.
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    try:
        with opener.open(request, timeout=60) as response:
            status, raw = response.status, response.read()
    except urllib.error.HTTPError as exc:
        status, raw = exc.code, exc.read()
    except OSError as exc:
        raise ReportChainError(f"{url} did not answer: {exc}") from exc
    try:
        answer = json.loads(raw)
    except ValueError as exc:
        raise ReportChainError(f"{url} answered HTTP {status} without JSON") from exc
    if not isinstance(answer, dict):
        raise ReportChainError(f"{url} answered HTTP {status} with an unexpected body")
    return status, answer


def served_model_info(base_url: str) -> dict[str, Any]:
    status, answer = _request(f"{base_url}/inference/model-info")
    if status != 200 or not isinstance(answer.get("data"), dict):
        raise ReportChainError(f"/inference/model-info answered HTTP {status}")
    return answer["data"]


def check_identity(info: dict[str, Any]) -> str:
    """version, source revision and weights hash: without them a stored result cannot be traced to a build."""
    provenance = info.get("provenance") if isinstance(info.get("provenance"), dict) else {}
    problems = []
    if not isinstance(info.get("version"), str) or not info["version"].strip():
        problems.append("version")
    if not GIT_REVISION_PATTERN.fullmatch(str(provenance.get("sourceRevision"))):
        problems.append("provenance.sourceRevision")
    if not SHA256_PATTERN.fullmatch(str(provenance.get("weightsSha256"))):
        problems.append("provenance.weightsSha256")
    if problems:
        raise ReportChainError("/inference/model-info has no valid " + ", ".join(problems))
    return f"{info['version']} built from {provenance['sourceRevision'][:12]}"


def check_resources(info: dict[str, Any], manifest: dict[str, Any]) -> str:
    resources = info.get("resources")
    if not isinstance(resources, dict):
        raise ReportChainError("/inference/model-info declares no resources")
    idle = resources.get("idleTimeoutSeconds")
    if type(idle) is not int or idle <= 0:
        raise ReportChainError("/inference/model-info declares no positive resources.idleTimeoutSeconds")
    if resources != manifest.get("resources"):
        raise ReportChainError("/inference/model-info resources differ from data/model_info.json")
    return f"Idle timeout {idle} s and GPU resources match data/model_info.json"


def _rendered(base_url: str, result: dict[str, Any], label: str) -> bytes:
    status, answer = _request(f"{base_url}{REPORT_ENDPOINT}", {"result": result})
    if status != 200 or answer.get("success") is not True:
        raise ReportChainError(f"{REPORT_ENDPOINT} answered HTTP {status} to {label}: {answer.get('message')}")
    data = answer.get("data")
    try:
        html = base64.b64decode(data["htmlBase64"], validate=True)
    except (KeyError, TypeError, ValueError, binascii.Error) as exc:
        raise ReportChainError(f"{REPORT_ENDPOINT} returned no htmlBase64 for {label}") from exc
    if b"<" not in html:
        raise ReportChainError(f"{REPORT_ENDPOINT} returned an empty report for {label}")
    return html


def check_report(base_url: str, info: dict[str, Any], directory: Path) -> str:
    """Render the model's example result bare, then as stored by the platform and filtered by api-pacs."""
    capabilities = info.get("capabilities") if isinstance(info.get("capabilities"), dict) else {}
    if capabilities.get("renderReport") is not True:
        raise ReportChainError(
            f"main.py serves {REPORT_ENDPOINT} but model-info does not declare capabilities.renderReport: "
            "api-pacs would never call it"
        )
    example = example_result(directory)
    bare = _rendered(base_url, example, "the model's own example result")
    stored = as_stored(example, str(info.get("modelName")))
    chain = _rendered(base_url, sent_to_model(stored), "the example as stored by the platform and sent by api-pacs")
    if chain != bare:
        raise ReportChainError("the keys the platform adds change the report")
    return f"Report rendered ({len(bare)} bytes), bare and through the platform chain"
