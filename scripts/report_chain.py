"""The path of a stored result to its report: predict -> study-service -> api-pacs -> /inference/render-report.

study-service adds top-level keys to the result a model wrote, api-pacs removes some of them, and the model
must accept what is left. The keys are listed in inference-models/tests/report_chain/platform_result_keys.json.
`sent_to_model` repeats the api-pacs filter (withoutPlatformKeys in render_report.go); both are held to the same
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
REPORT_ROUTE_PATTERN = re.compile(r"""@\w+\.post\(\s*["']/inference/render-report["']""")
REPORT_LANGUAGES = ("en", "fr")  # what api-pacs asks for: reportLanguage in render_report.go
PROVENANCE_FIELDS = ("sourceRepository", "sourceRevision", "modelRepository", "modelRevision", "weightsPath",
                     "weightsSha256")


class ReportChainError(RuntimeError):
    """A stored result of this model would not reach its report."""


def contract() -> dict[str, Any]:
    return json.loads(PLATFORM_KEYS_PATH.read_text(encoding="utf-8"))


def has_report_endpoint(directory: Path) -> bool:
    main = directory / "main.py"
    return main.is_file() and REPORT_ROUTE_PATTERN.search(main.read_text(encoding="utf-8")) is not None


def declares_report(info: dict[str, Any]) -> bool:
    capabilities = info.get("capabilities")
    return isinstance(capabilities, dict) and capabilities.get("renderReport") is True


def require_endpoint_and_declaration_agree(directory: Path, info: dict[str, Any], source: str) -> bool:
    """True for a model with a report, False for one without. api-pacs asks for the report of a model that declares
    one, and of no other; the checks here find the endpoint in main.py. One without the other is an error."""
    served, declared = has_report_endpoint(directory), declares_report(info)
    if served and not declared:
        raise ReportChainError(
            f"main.py serves {REPORT_ENDPOINT} but {source} does not declare capabilities.renderReport: "
            "api-pacs would never call it")
    if declared and not served:
        raise ReportChainError(
            f"{source} declares capabilities.renderReport but main.py has no @app.post(\"{REPORT_ENDPOINT}\")")
    return served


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


def takes_language(directory: Path) -> bool:
    """docs/openapi.json documents the `language` query parameter of the report. api-pacs sends it to every model;
    one without the option ignores it."""
    document = json.loads((directory / "docs" / "openapi.json").read_text(encoding="utf-8"))
    parameters = document["paths"][REPORT_ENDPOINT]["post"].get("parameters") or []
    return any(parameter.get("name") == "language" and parameter.get("in") == "query" for parameter in parameters)


def language_query(language: str | None) -> str:
    return "" if language is None else f"language={language}"


def as_stored(result: dict[str, Any], model_name: str) -> dict[str, Any]:
    """The result as study-service stores it: with every key the platform can add for this model."""
    stored = copy.deepcopy(result)
    for entry in contract()["keys"]:
        if "*" in entry["models"] or model_name in entry["models"]:
            stored[entry["key"]] = copy.deepcopy(entry["example"])
    return stored


def sent_to_model(stored: Any) -> Any:
    """What api-pacs sends to the model for this stored result."""
    if not isinstance(stored, dict):
        return stored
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


def served_model_facts(base_url: str) -> dict[str, Any]:
    status, answer = _request(f"{base_url}/inference/model-facts")
    if status != 200 or not isinstance(answer.get("data"), dict):
        raise ReportChainError(f"/inference/model-facts answered HTTP {status}")
    return answer["data"]


def check_input_requirements(served: dict[str, Any], source: dict[str, Any]) -> str:
    """The container serves the start rule of its source (``input_requirements.partial_exam``, read by api-pacs). A
    container that lost the block waits for the whole exam; one that gained or changed it starts on other series, more
    or fewer, than released. A served ``null`` is not an omitted key."""
    key = "input_requirements"
    if (key in served) != (key in source):
        raise ReportChainError(
            f"/inference/model-facts: {key} is {'served' if key in served else 'not served'}, "
            f"and the model's source {'has' if key in source else 'does not have'} it")
    if key not in source:
        return "No input_requirements.partial_exam: the model waits for the whole exam"
    # Compared as JSON text: in Python 2 == 2.0, and the block takes whole numbers only.
    if json.dumps(served[key], sort_keys=True) != json.dumps(source[key], sort_keys=True):
        raise ReportChainError(
            f"/inference/model-facts: {key} is {served[key]!r}, the model's source has {source[key]!r}")
    return f"input_requirements is served as released: {source[key]!r}"


def check_identity(info: dict[str, Any], expected: dict[str, Any]) -> str:
    """The container is the expected build. `expected` has the modelId, modelName, version and provenance of the
    release metadata or of the catalog entry; a value that is missing there is an error, not a skipped comparison."""
    fields = {name: (info.get(name), expected.get(name)) for name in ("modelId", "modelName", "version")}
    if expected.get("provenance") is not None:
        served = info.get("provenance") if isinstance(info.get("provenance"), dict) else {}
        fields.update({f"provenance.{name}": (served.get(name), expected["provenance"].get(name))
                       for name in PROVENANCE_FIELDS})
        same_outputs = served.get("sameOutputsAs"), expected["provenance"].get("sameOutputsAs")
        if same_outputs[0] != same_outputs[1]:
            raise ReportChainError("/inference/model-info: provenance.sameOutputsAs is {!r}, expected {!r}".format(
                *same_outputs))
    elif info.get("provenance") is not None:
        raise ReportChainError("/inference/model-info has a provenance, but none is expected")
    unknown = [name for name, (_, want) in fields.items() if not isinstance(want, str) or not want.strip()]
    if unknown:
        raise ReportChainError("No expected value for " + ", ".join(unknown))
    wrong = [f"{name} is {got!r}, expected {want!r}" for name, (got, want) in fields.items() if got != want]
    if wrong:
        raise ReportChainError("/inference/model-info: " + "; ".join(wrong))
    if expected.get("provenance") is None:
        return f"{info['modelName']} {info['version']}"
    return f"{info['modelName']} {info['version']} built from {expected['provenance']['sourceRevision'][:12]}"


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


def _rendered(base_url: str, result: dict[str, Any], label: str, language: str | None = None) -> bytes:
    if language is not None:
        label = f"{label}, language {language}"
    query = language_query(language)
    status, answer = _request(f"{base_url}{REPORT_ENDPOINT}" + (f"?{query}" if query else ""), {"result": result})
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


def check_report(base_url: str, info: dict[str, Any], directory: Path) -> str | None:
    """Render the model's example result bare, then as stored by the platform and filtered by api-pacs, without a
    language and in each language the viewer can ask for. None for a model without a report."""
    if not require_endpoint_and_declaration_agree(directory, info, "/inference/model-info"):
        return None
    manifest = json.loads((directory / "data" / "model_info.json").read_text(encoding="utf-8"))

    def render(result: dict[str, Any], label: str) -> dict[str | None, bytes]:
        sent = sent_to_model(as_stored(result, manifest["modelName"]))
        reports = {}
        for language in (None, *REPORT_LANGUAGES):
            bare = _rendered(base_url, result, label, language)
            chain = _rendered(base_url, sent, f"{label} as stored by the platform and sent by api-pacs", language)
            if chain != bare:
                raise ReportChainError("the keys the platform adds change the report")
            reports[language] = bare
        return reports

    reports = render(example_result(directory), "the model's own example result")
    size = f"Report rendered ({len(reports[None])} bytes), bare and through the platform chain"
    if takes_language(directory):
        prediction = documented_prediction(directory)
        if reports["en"] == reports["fr"] and prediction is not None:
            # The first example can be a result of an older version, from before the report had a language (JEPA).
            reports = render(prediction, "the documented predict result")
        if reports["en"] == reports["fr"]:
            raise ReportChainError("docs/openapi.json documents a report language, but the reports in English and "
                                   "French are the same")
        return f"{size}, in English and in French"
    if len(set(reports.values())) != 1:
        raise ReportChainError("the report follows the language parameter, but docs/openapi.json does not document it")
    return f"{size}; no language option"
