import ast
import asyncio
import configparser
import importlib.util
import json
import os
import re
import sys
import tempfile
import unittest
from pathlib import Path

REPOSITORY_ROOT = Path(__file__).resolve().parents[2]
TEMPLATE_ROOT = REPOSITORY_ROOT / "inference-model-template"
RESOURCE_MODULE_PATH = TEMPLATE_ROOT / "utils" / "resource_config.py"


def load_resource_module():
    spec = importlib.util.spec_from_file_location("pacs_ai_resource_config", RESOURCE_MODULE_PATH)
    if spec is None or spec.loader is None:
        raise RuntimeError(f"Unable to load {RESOURCE_MODULE_PATH}")
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


RESOURCE_CONFIG = load_resource_module()


def discover_model_manifests() -> list[Path]:
    manifests = sorted((REPOSITORY_ROOT / "inference-models").glob("**/data/model_info.json"))
    return [TEMPLATE_ROOT / "data" / "model_info.json", *manifests]


def active_nginx_listeners(config: str) -> list[str]:
    listeners = []
    for line in config.splitlines():
        active_line = line.split("#", maxsplit=1)[0].strip()
        if not active_line.startswith("listen ") or not active_line.endswith(";"):
            continue
        listeners.append(active_line.removeprefix("listen ").removesuffix(";").strip())
    return listeners


def proxied_locations(config: str) -> list[tuple[str, dict[str, str]]]:
    """Each block with a proxy_pass, with the simple directives that apply there (inherited ones included)."""
    config = re.sub(r"#[^\n]*", "", config)
    blocks, found = [("", {})], []
    for text, end in re.findall(r"([^;{}]*)([;{}])", config):
        words = text.split()
        if words[:1] == ["include"] and words[1:] != ["/etc/nginx/mime.types"]:
            raise ValueError(f"{' '.join(words)}: the content of this file is not checked; write it in nginx.conf")
        if end == "{":
            blocks.append((" ".join(words), dict(blocks[-1][1], proxy_pass=None)))
        elif end == "}":
            name, directives = blocks.pop()
            if directives.get("proxy_pass"):
                found.append((name, directives))
        elif words:
            blocks[-1][1][words[0]] = " ".join(words[1:])
    return found


def nginx_seconds(value: str) -> int:
    match = re.fullmatch(r"(\d+)(s|m|h)?", value)
    if match is None:
        raise ValueError(f"unexpected nginx time {value!r}")
    return int(match[1]) * {None: 1, "s": 1, "m": 60, "h": 3600}[match[2]]


def platform_prediction_seconds() -> int:
    """How long api-pacs waits for a prediction. study-service waits as long when it calls a model directly
    (INFERENCE_TIMEOUT in cardio-agent, study-service/src/services/inference_runner.py)."""
    source = (REPOSITORY_ROOT / "api-pacs/infrastructures/providers/api/dockerinference/dockerinference.go").read_text(
        encoding="utf-8")
    match = re.search(r"var predictionClient = &http\.Client\{\s*Timeout: (\d+) \* time\.Minute,", source)
    if match is None:
        raise ValueError("the timeout of predictionClient was not found in dockerinference.go")
    return int(match[1]) * 60


def exposed_docker_ports(dockerfile: str) -> list[str]:
    ports = []
    for line in dockerfile.splitlines():
        tokens = line.split("#", maxsplit=1)[0].split()
        if tokens and tokens[0].upper() == "EXPOSE":
            ports.extend(tokens[1:])
    return ports


def load_template_main():
    spec = importlib.util.spec_from_file_location(
        "pacs_ai_model_template_main", TEMPLATE_ROOT / "main.py"
    )
    if spec is None or spec.loader is None:
        raise RuntimeError("Unable to load inference-model-template/main.py")
    module = importlib.util.module_from_spec(spec)
    previous_directory = Path.cwd()
    sys.path.insert(0, str(TEMPLATE_ROOT))
    try:
        os.chdir(TEMPLATE_ROOT)
        spec.loader.exec_module(module)
    finally:
        os.chdir(previous_directory)
        sys.path.remove(str(TEMPLATE_ROOT))
    return module


def calls_named(node: ast.AST, object_name: str, method_name: str) -> bool:
    for child in ast.walk(node):
        if not isinstance(child, ast.Call) or not isinstance(child.func, ast.Attribute):
            continue
        owner = child.func.value
        if (
            child.func.attr == method_name
            and isinstance(owner, ast.Name)
            and owner.id == object_name
        ):
            return True
    return False


class ModelResourceContractTests(unittest.TestCase):
    def valid_provenance(self, **overrides):
        provenance = {
            "sourceRepository": "HeartWise-AI/pacs-ai-backend",
            "sourceRevision": "a" * 40,
            "modelRepository": "heartwise/example-model",
            "modelRevision": "b" * 40,
            "weightsPath": "release/models/model.pt",
            "weightsSha256": "c" * 64,
        }
        provenance.update(overrides)
        return provenance

    def valid_model_info(self, **resource_overrides):
        resources = {
            "gpuRequired": True,
            "residentMemoryMiB": 100,
            "peakMemoryMiB": 200,
            "maxConcurrentInferences": 1,
            "idleTimeoutSeconds": 600,
        }
        resources.update(resource_overrides)
        return {
            "modelId": "TestModel",
            "modelName": "Test Model",
            "version": "1.0.0",
            "resources": resources,
        }

    def test_valid_gpu_and_cpu_contracts(self):
        gpu = RESOURCE_CONFIG.ModelInfo.model_validate(self.valid_model_info())
        self.assertTrue(gpu.resources.gpuRequired)

        cpu = RESOURCE_CONFIG.ModelInfo.model_validate(
            self.valid_model_info(
                gpuRequired=False,
                residentMemoryMiB=0,
                peakMemoryMiB=0,
            )
        )
        self.assertFalse(cpu.resources.gpuRequired)

    def test_provenance_is_optional_but_strict_when_present(self):
        legacy = RESOURCE_CONFIG.ModelInfo.model_validate(self.valid_model_info())
        self.assertIsNone(legacy.provenance)

        aware = self.valid_model_info()
        aware["provenance"] = self.valid_provenance(sourceRevision=None)
        validated = RESOURCE_CONFIG.ModelInfo.model_validate(aware)
        self.assertEqual("heartwise/example-model", validated.provenance.modelRepository)
        self.assertIsNone(validated.provenance.sourceRevision)

    def test_incomplete_or_null_provenance_is_rejected(self):
        null_provenance = self.valid_model_info()
        null_provenance["provenance"] = None
        with self.assertRaises(ValueError):
            RESOURCE_CONFIG.ModelInfo.model_validate(null_provenance)

        for field in (
            "sourceRepository",
            "sourceRevision",
            "modelRepository",
            "modelRevision",
            "weightsPath",
            "weightsSha256",
        ):
            with self.subTest(field=field):
                model_info = self.valid_model_info()
                model_info["provenance"] = self.valid_provenance()
                model_info["provenance"].pop(field)
                with self.assertRaises(ValueError) as context:
                    RESOURCE_CONFIG.ModelInfo.model_validate(model_info)
                self.assertIn(field, str(context.exception))

    def test_same_outputs_block_is_served_as_declared_and_omitted_when_absent(self):
        model_info = self.valid_model_info()
        for block in (None, {"version": "2.2.6", "checkedFor": "2.2.9"}):
            model_info["provenance"] = self.valid_provenance(**({"sameOutputsAs": block} if block else {}))
            served = RESOURCE_CONFIG.model_info_payload(
                RESOURCE_CONFIG.ModelInfo.model_validate(model_info), "d" * 40, "2.2.9")
            self.assertEqual({**model_info["provenance"], "sourceRevision": "d" * 40}, served["provenance"])
        for wrong in (None, {}, {"version": "2.2.6"}, {"version": "latest", "checkedFor": "2.2.9"},
                      {"version": "2.2.6", "checkedFor": "2.2.9", "by": "me"}):
            with self.subTest(wrong), self.assertRaises(RESOURCE_CONFIG.ValidationError):
                model_info["provenance"] = self.valid_provenance(sameOutputsAs=wrong)
                RESOURCE_CONFIG.ModelInfo.model_validate(model_info)

    def test_malformed_provenance_is_rejected(self):
        invalid_values = {
            "source repository URL": {"sourceRepository": "https://github.com/repo"},
            "model repository without owner": {"modelRepository": "model"},
            "uppercase source revision": {"sourceRevision": "A" * 40},
            "short model revision": {"modelRevision": "b" * 39},
            "absolute weights path": {"weightsPath": "/models/model.pt"},
            "parent weights path": {"weightsPath": "release/../model.pt"},
            "backslash weights path": {"weightsPath": "release\\model.pt"},
            "uppercase checksum": {"weightsSha256": "C" * 64},
            "short checksum": {"weightsSha256": "c" * 63},
            "unknown field": {"unexpected": "value"},
        }

        for name, overrides in invalid_values.items():
            with self.subTest(name=name):
                model_info = self.valid_model_info()
                model_info["provenance"] = self.valid_provenance(**overrides)
                with self.assertRaises(ValueError):
                    RESOURCE_CONFIG.ModelInfo.model_validate(model_info)

    def test_model_info_payload_stamps_and_validates_source_revision(self):
        model_info_payload = self.valid_model_info()
        model_info_payload["provenance"] = self.valid_provenance(sourceRevision=None)
        model_info = RESOURCE_CONFIG.ModelInfo.model_validate(model_info_payload)

        revision = "d" * 40
        payload = RESOURCE_CONFIG.model_info_payload(model_info, source_revision=revision)
        self.assertEqual(revision, payload["provenance"]["sourceRevision"])

        with self.assertRaises(ValueError):
            RESOURCE_CONFIG.model_info_payload(
                model_info, source_revision="not-an-immutable-revision"
            )

        legacy = RESOURCE_CONFIG.ModelInfo.model_validate(self.valid_model_info())
        self.assertNotIn("provenance", RESOURCE_CONFIG.model_info_payload(legacy, revision))

    def test_invalid_contracts_are_rejected(self):
        invalid_cases = {
            "missing resources": {
                key: value for key, value in self.valid_model_info().items() if key != "resources"
            },
            "string integer": self.valid_model_info(residentMemoryMiB="100"),
            "floating point integer": self.valid_model_info(peakMemoryMiB=200.5),
            "zero GPU memory": self.valid_model_info(residentMemoryMiB=0),
            "negative GPU memory": self.valid_model_info(peakMemoryMiB=-1),
            "peak below resident": self.valid_model_info(peakMemoryMiB=99),
            "zero concurrency": self.valid_model_info(maxConcurrentInferences=0),
            "unsupported V1 concurrency": self.valid_model_info(maxConcurrentInferences=2),
            "zero idle timeout": self.valid_model_info(idleTimeoutSeconds=0),
            "CPU with GPU memory": self.valid_model_info(gpuRequired=False),
        }

        for name, model_info in invalid_cases.items():
            with self.subTest(name=name), self.assertRaises(ValueError):
                RESOURCE_CONFIG.ModelInfo.model_validate(model_info)

    def test_every_resource_field_is_required(self):
        for field in (
            "gpuRequired",
            "residentMemoryMiB",
            "peakMemoryMiB",
            "maxConcurrentInferences",
            "idleTimeoutSeconds",
        ):
            with self.subTest(field=field):
                model_info = self.valid_model_info()
                model_info["resources"].pop(field)
                with self.assertRaises(ValueError) as context:
                    RESOURCE_CONFIG.ModelInfo.model_validate(model_info)
                self.assertIn(field, str(context.exception))

    def test_loader_error_names_model_path_and_invalid_field(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "model_info.json"
            path.write_text(json.dumps(self.valid_model_info(peakMemoryMiB=10)), encoding="utf-8")

            with self.assertRaises(ValueError) as context:
                RESOURCE_CONFIG.load_model_info(path)

        message = str(context.exception)
        self.assertIn("TestModel", message)
        self.assertIn("model_info.json", message)
        self.assertIn("peakMemoryMiB", message)

    def test_semaphore_serializes_and_releases_after_failure(self):
        async def exercise():
            model_info = RESOURCE_CONFIG.ModelInfo.model_validate(self.valid_model_info())
            semaphore = RESOURCE_CONFIG.create_inference_semaphore(model_info)
            active = 0
            max_active = 0

            async def prediction(should_fail=False):
                nonlocal active, max_active
                async with semaphore:
                    active += 1
                    max_active = max(max_active, active)
                    await asyncio.sleep(0.01)
                    active -= 1
                    if should_fail:
                        raise RuntimeError("prediction failed")

            await asyncio.gather(prediction(), prediction())
            with self.assertRaises(RuntimeError):
                await prediction(should_fail=True)
            await asyncio.wait_for(prediction(), timeout=0.5)
            return max_active

        self.assertEqual(1, asyncio.run(exercise()))

    def test_template_endpoint_serializes_load_and_prediction_and_recovers(self):
        template_main = load_template_main()

        class PredictionServiceDouble:
            is_initialized = False

            def __init__(self):
                self.active = 0
                self.max_active = 0
                self.fail_next_load = False

            def load_model(self, _config):
                if self.fail_next_load:
                    self.fail_next_load = False
                    raise RuntimeError("load failed")
                self.is_initialized = True

            async def predict(self, _request):
                self.active += 1
                self.max_active = max(self.max_active, self.active)
                await asyncio.sleep(0.01)
                self.active -= 1
                return True, {"predictions": [], "modelRecommendations": None}

        async def exercise():
            service = PredictionServiceDouble()
            template_main.PredictionService = service
            template_main.inference_lock = asyncio.Semaphore(1)
            template_main.model_lifecycle = template_main.ModelLifecycle(
                service,
                template_main.config,
                template_main.inference_lock,
                process_terminator=lambda _pid, _signal: None,
            )
            request = template_main.PredictRequest(outputMode="JSON")

            concurrent = await asyncio.gather(
                template_main.predict(request),
                template_main.predict(request),
            )
            service.fail_next_load = True
            failed = await template_main.predict(request)
            recovered = await asyncio.wait_for(template_main.predict(request), timeout=0.5)
            return service.max_active, concurrent, failed, recovered

        max_active, concurrent, failed, recovered = asyncio.run(exercise())
        self.assertEqual(1, max_active)
        self.assertEqual([200, 200], [response.status_code for response in concurrent])
        self.assertEqual(500, failed.status_code)
        self.assertEqual(200, recovered.status_code)

    def test_every_model_declares_resources_and_uses_lifecycle_semaphore(self):
        manifests = discover_model_manifests()
        self.assertGreaterEqual(len(manifests), 19)
        provenance_manifests = []
        canonical_resource_module = RESOURCE_MODULE_PATH.read_text(encoding="utf-8")
        canonical_lifecycle_module = (TEMPLATE_ROOT / "utils" / "model_lifecycle.py").read_text(
            encoding="utf-8"
        )

        for manifest_path in manifests:
            with self.subTest(manifest=str(manifest_path.relative_to(REPOSITORY_ROOT))):
                model_root = manifest_path.parent.parent
                raw_model_info = json.loads(manifest_path.read_text(encoding="utf-8"))
                model_info = RESOURCE_CONFIG.load_model_info(manifest_path)
                self.assertEqual(1, model_info.resources.maxConcurrentInferences)
                self.assertEqual(
                    raw_model_info,
                    RESOURCE_CONFIG.model_info_payload(model_info),
                )
                if model_info.provenance is not None:
                    provenance_manifests.append(str(manifest_path.relative_to(REPOSITORY_ROOT)))

                local_resource_module = model_root / "utils" / "resource_config.py"
                self.assertTrue(local_resource_module.is_file())
                self.assertEqual(
                    canonical_resource_module,
                    local_resource_module.read_text(encoding="utf-8"),
                )
                local_lifecycle_module = model_root / "utils" / "model_lifecycle.py"
                self.assertTrue(local_lifecycle_module.is_file())
                self.assertEqual(
                    canonical_lifecycle_module,
                    local_lifecycle_module.read_text(encoding="utf-8"),
                )

                main_path = model_root / "main.py"
                tree = ast.parse(main_path.read_text(encoding="utf-8"), filename=str(main_path))

                hardcoded_semaphores = [
                    node
                    for node in ast.walk(tree)
                    if isinstance(node, ast.Call)
                    and isinstance(node.func, ast.Attribute)
                    and isinstance(node.func.value, ast.Name)
                    and node.func.value.id == "asyncio"
                    and node.func.attr == "Semaphore"
                ]
                self.assertEqual([], hardcoded_semaphores)

                configured_lock = any(
                    isinstance(node, ast.Assign)
                    and any(
                        isinstance(target, ast.Name) and target.id == "inference_lock"
                        for target in node.targets
                    )
                    and isinstance(node.value, ast.Call)
                    and isinstance(node.value.func, ast.Name)
                    and node.value.func.id == "create_inference_semaphore"
                    for node in ast.walk(tree)
                )
                self.assertTrue(configured_lock)

                configured_lifecycle = any(
                    isinstance(node, ast.Assign)
                    and any(
                        isinstance(target, ast.Name) and target.id == "model_lifecycle"
                        for target in node.targets
                    )
                    and isinstance(node.value, ast.Call)
                    and isinstance(node.value.func, ast.Name)
                    and node.value.func.id == "ModelLifecycle"
                    and len(node.value.args) == 3
                    and isinstance(node.value.args[2], ast.Name)
                    and node.value.args[2].id == "inference_lock"
                    for node in ast.walk(tree)
                )
                self.assertTrue(configured_lifecycle)

                predict_functions = [
                    node
                    for node in tree.body
                    if isinstance(node, ast.AsyncFunctionDef) and node.name == "predict"
                ]
                self.assertEqual(1, len(predict_functions))
                critical_sections = [
                    node
                    for node in ast.walk(predict_functions[0])
                    if isinstance(node, ast.AsyncWith)
                    and any(
                        isinstance(item.context_expr, ast.Call)
                        and isinstance(item.context_expr.func, ast.Attribute)
                        and isinstance(item.context_expr.func.value, ast.Name)
                        and item.context_expr.func.value.id == "model_lifecycle"
                        and item.context_expr.func.attr == "inference"
                        for item in node.items
                    )
                ]
                self.assertEqual(1, len(critical_sections))
                self.assertTrue(
                    calls_named(critical_sections[0], "PredictionService", "load_model")
                )
                self.assertTrue(calls_named(critical_sections[0], "PredictionService", "predict"))

                source = main_path.read_text(encoding="utf-8")
                self.assertIn("install_model_lifecycle_routes(app, model_lifecycle)", source)
                self.assertIn("if records_model_activity(request.url.path):", source)
                self.assertIn("served_model_info = model_info_payload(", source)
                self.assertIn(
                    'source_revision=os.getenv("PACS_AI_SOURCE_REVISION") or None',
                    source,
                )
                self.assertIn("data=served_model_info", source)

                openapi_path = model_root / "docs" / "openapi.json"
                openapi = json.loads(openapi_path.read_text(encoding="utf-8"))
                self.assertIn("/inference/model/runtime", openapi["paths"])
                self.assertIn("/inference/model/load", openapi["paths"])
                self.assertIn("/inference/model/unload", openapi["paths"])

        self.assertIn(
            "inference-models/DeepCORO-SYNTAX/data/model_info.json",
            provenance_manifests,
        )

    def test_inference_servers_are_single_worker_and_supervised(self):
        model_roots = [path.parent.parent for path in discover_model_manifests()]
        for model_root in model_roots:
            with self.subTest(model=str(model_root.relative_to(REPOSITORY_ROOT))):
                config_paths = list(model_root.glob("supervisord*.conf"))
                self.assertTrue(config_paths)
                for config_path in config_paths:
                    supervisor = configparser.ConfigParser(interpolation=None)
                    supervisor.read(config_path, encoding="utf-8")
                    self.assertTrue(supervisor.getboolean("program:api", "autostart"))
                    self.assertTrue(supervisor.getboolean("program:api", "autorestart"))

                    command_lines = [
                        line.strip()
                        for line in config_path.read_text(encoding="utf-8").splitlines()
                        if line.strip().startswith("command=") and "uvicorn" in line
                    ]
                    for command in command_lines:
                        self.assertNotIn("--workers", command)
                        self.assertNotIn(" -w ", command)

    def test_inference_nginx_configs_listen_on_backend_proxy_port(self):
        model_roots = [path.parent.parent for path in discover_model_manifests()]
        for model_root in model_roots:
            nginx_path = model_root / "nginx.conf"
            if not nginx_path.is_file():
                continue
            with self.subTest(model=str(model_root.relative_to(REPOSITORY_ROOT))):
                nginx_config = nginx_path.read_text(encoding="utf-8")
                self.assertEqual(["80"], active_nginx_listeners(nginx_config))

    def test_nginx_waits_as_long_as_the_platform_for_a_prediction(self):
        """Without these directives nginx answers 504 after 60 seconds while the model is still computing: a study of
        35 videos failed that way on 2026-12-23."""
        expected = platform_prediction_seconds()
        self.assertGreaterEqual(expected, 300)
        configs = [TEMPLATE_ROOT / "nginx.conf",
                   *(manifest.parents[1] / "nginx.conf" for manifest in discover_model_manifests()[1:])]
        self.assertEqual(set((REPOSITORY_ROOT / "inference-models").glob("**/nginx.conf")), set(configs[1:]))
        for path in configs:
            locations = proxied_locations(path.read_text(encoding="utf-8"))
            with self.subTest(path.relative_to(REPOSITORY_ROOT).as_posix()):
                self.assertTrue(locations, "no location with proxy_pass")
                for location, directives in locations:
                    for name in ("proxy_read_timeout", "proxy_send_timeout"):
                        self.assertGreaterEqual(nginx_seconds(directives.get(name, "60s")), expected,
                                                f"{location}: {name}")

    def test_an_nginx_include_that_the_timeout_test_cannot_read_is_refused(self):
        location = "location /api/ { proxy_pass http://localhost:8000/; proxy_read_timeout 300s; }"
        self.assertEqual(["location /api/"], [name for name, _ in proxied_locations(
            f"http {{ include /etc/nginx/mime.types; # include other.conf;\n server {{ {location} }} }}")])
        for include in ("include conf.d/*.conf;", "include /etc/nginx/proxy_params;"):
            for config in (f"http {{ {include} server {{ {location} }} }}",
                           f"http {{ server {{ {location.replace('}', include + ' }')} }} }}"):
                with self.subTest(config), self.assertRaisesRegex(ValueError, "include"):
                    proxied_locations(config)

    def test_braingpt_dockerfile_exposes_backend_proxy_port(self):
        dockerfile = REPOSITORY_ROOT / "inference-models" / "BrainGPT_v1" / "Dockerfile"
        self.assertEqual(["80"], exposed_docker_ports(dockerfile.read_text(encoding="utf-8")))

    def test_port_directive_parsers_ignore_comments_and_detect_conflicts(self):
        nginx_config = "listen 80;\n# listen 8000;\nlisten 9000; # conflict\n"
        dockerfile = "EXPOSE 80\n# EXPOSE 8000\nEXPOSE 9000 # conflict\n"
        self.assertEqual(["80", "9000"], active_nginx_listeners(nginx_config))
        self.assertEqual(["80", "9000"], exposed_docker_ports(dockerfile))


if __name__ == "__main__":
    unittest.main()
