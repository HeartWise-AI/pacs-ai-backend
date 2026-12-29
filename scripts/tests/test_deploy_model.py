import json
import os
import subprocess
import tempfile
import textwrap
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).parents[2]
SCRIPT_PATH = REPO_ROOT / "scripts" / "deploy-model.sh"
MODEL_PATH = REPO_ROOT / "inference-models" / "CathEF-CLIP"
LEGACY_MODEL_PATH = REPO_ROOT / "inference-models" / "DeepRV"
DEEPCORO_SYNTAX_PATH = REPO_ROOT / "inference-models" / "DeepCORO-SYNTAX"


FAKE_CURL = r"""
#!/usr/bin/env python3
import json
import os
import sys
from pathlib import Path

args = sys.argv[1:]
body = sys.stdin.read() if "@-" in args else ""
log_path = Path(os.environ["FAKE_CURL_LOG"])
with log_path.open("a", encoding="utf-8") as handle:
    handle.write(json.dumps({"args": args, "body": body}) + "\n")

url = args[-1]
if url.endswith("/v1/iam/login"):
    print(os.environ.get("FAKE_LOGIN_RESPONSE", json.dumps({
        "success": True,
        "data": {"sessionToken": "test-session-token"},
    })))
elif url.endswith("/v1/inference/model/list"):
    counter_path = Path(os.environ["FAKE_LIST_COUNTER"])
    count = int(counter_path.read_text(encoding="utf-8")) if counter_path.exists() else 0
    counter_path.write_text(str(count + 1), encoding="utf-8")
    if count == 0:
        print(json.dumps({"success": True, "data": []}))
    else:
        print(json.dumps({
            "success": True,
            "data": [{
                "id": "model-id",
                "name": "CathEF-CLIP",
                "container": {"id": "container-id"},
            }],
        }))
elif url.endswith("/v1/inference/model/add"):
    print(json.dumps({"success": True, "data": {}}))
elif url.endswith("/v1/inference/model/proxy/container/container-id/info"):
    print(json.dumps({"success": True, "data": {"version": "1.0.0"}}))
else:
    print(json.dumps({"success": False, "message": "Unexpected test URL: " + url}))
"""


class DeployModelAuthenticationTests(unittest.TestCase):
    def run_script(self, *, api_base_url="http://127.0.0.1:8000", login_response=None):
        temp_dir = tempfile.TemporaryDirectory()
        self.addCleanup(temp_dir.cleanup)
        root = Path(temp_dir.name)
        fake_bin = root / "bin"
        fake_bin.mkdir()

        fake_curl = fake_bin / "curl"
        fake_curl.write_text(textwrap.dedent(FAKE_CURL).lstrip(), encoding="utf-8")
        fake_curl.chmod(0o755)

        fake_docker = fake_bin / "docker"
        fake_docker.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
        fake_docker.chmod(0o755)

        env_file = root / ".env.deploy"
        env_file.write_text(
            textwrap.dedent(
                f"""
                DOCKERHUB_USER=heartwisehub
                IMAGE_PREFIX=pacs-ai
                API_BASE_URL={api_base_url}
                TENANT_ID=test-tenant
                PACS_ADMIN_EMAIL=admin@example.com
                PACS_ADMIN_PASSWORD=test-secret-password
                DEFAULT_OUTPUT_MODE=HTML
                """
            ).lstrip(),
            encoding="utf-8",
        )

        curl_log = root / "curl.jsonl"
        environment = os.environ.copy()
        environment.update(
            {
                "DEPLOY_ENV_FILE": str(env_file),
                "FAKE_CURL_LOG": str(curl_log),
                "FAKE_LIST_COUNTER": str(root / "list-counter"),
                "PATH": f"{fake_bin}:{environment['PATH']}",
            }
        )
        if login_response is not None:
            environment["FAKE_LOGIN_RESPONSE"] = json.dumps(login_response)

        result = subprocess.run(
            [str(SCRIPT_PATH), str(MODEL_PATH), "--register-only"],
            cwd=REPO_ROOT,
            env=environment,
            text=True,
            capture_output=True,
            check=False,
        )
        calls = []
        if curl_log.exists():
            calls = [
                json.loads(line) for line in curl_log.read_text(encoding="utf-8").splitlines()
            ]
        return result, calls

    def test_register_only_uses_current_server_login_contract(self):
        result, calls = self.run_script()

        self.assertEqual(0, result.returncode, result.stderr)
        login_calls = [call for call in calls if call["args"][-1].endswith("/v1/iam/login")]
        self.assertEqual(1, len(login_calls))
        self.assertEqual(
            {
                "tenantId": "test-tenant",
                "email": "admin@example.com",
                "password": "test-secret-password",
            },
            json.loads(login_calls[0]["body"]),
        )
        self.assertNotIn("identitytoolkit.googleapis.com", json.dumps(calls))
        self.assertNotIn("test-secret-password", result.stdout + result.stderr)
        self.assertIn("Authenticated.", result.stdout)
        self.assertIn("Model registered.", result.stdout)

    def test_login_failure_reports_error_code_and_challenge_without_secret(self):
        result, _ = self.run_script(
            login_response={
                "success": False,
                "message": "Additional verification is required.",
                "errorCode": "LOGIN_CHALLENGE_REQUIRED",
                "data": {"challengeRequired": True},
            }
        )

        self.assertNotEqual(0, result.returncode)
        self.assertIn("LOGIN_CHALLENGE_REQUIRED", result.stderr)
        self.assertIn("interactive login challenge required", result.stderr)
        self.assertNotIn("test-secret-password", result.stdout + result.stderr)

    def test_remote_plain_http_api_is_rejected_before_login(self):
        result, calls = self.run_script(api_base_url="http://pacs.example.com")

        self.assertNotEqual(0, result.returncode)
        self.assertIn("API_BASE_URL must use HTTPS", result.stderr)
        self.assertEqual([], calls)

    def test_loopback_prefix_cannot_hide_a_remote_plain_http_host(self):
        result, calls = self.run_script(api_base_url="http://localhost:8000@pacs.example.com")

        self.assertNotEqual(0, result.returncode)
        self.assertIn("API_BASE_URL must use HTTPS", result.stderr)
        self.assertEqual([], calls)

    def run_build_script(self, *, model_path=LEGACY_MODEL_PATH, publish_latest=False, extra=(), extra_environment=None):
        temp_dir = tempfile.TemporaryDirectory()
        self.addCleanup(temp_dir.cleanup)
        root = Path(temp_dir.name)
        fake_bin = root / "bin"
        fake_bin.mkdir()

        docker_log = root / "docker.json"
        fake_docker = fake_bin / "docker"
        fake_docker.write_text(
            textwrap.dedent(
                """
                #!/usr/bin/env python3
                import json
                import os
                import sys
                from pathlib import Path

                Path(os.environ["FAKE_DOCKER_LOG"]).write_text(
                    json.dumps(sys.argv[1:]), encoding="utf-8"
                )
                """
            ).lstrip(),
            encoding="utf-8",
        )
        fake_docker.chmod(0o755)

        env_file = root / ".env.deploy"
        env_file.write_text("DOCKERHUB_USER=heartwisehub\n", encoding="utf-8")
        token_file = root / "hf_token.txt"
        token_file.write_text("test-token\n", encoding="utf-8")

        environment = os.environ.copy()
        environment.update(
            {
                "DEPLOY_ENV_FILE": str(env_file),
                "FAKE_DOCKER_LOG": str(docker_log),
                "PATH": f"{fake_bin}:{environment['PATH']}",
            }
        )
        arguments = [
            str(SCRIPT_PATH),
            str(model_path),
            "--hf-token-file",
            str(token_file),
            "--build-only",
        ]
        if publish_latest:
            arguments.append("--publish-latest")
        arguments.extend(extra)
        environment.update(extra_environment or {})
        result = subprocess.run(
            arguments,
            cwd=REPO_ROOT,
            env=environment,
            text=True,
            capture_output=True,
            check=False,
        )

        docker_args = None
        if docker_log.exists():
            docker_args = json.loads(docker_log.read_text(encoding="utf-8"))
        return result, docker_args, token_file

    def test_legacy_build_passes_token_as_secret_without_publishing_latest(self):
        result, docker_args, token_file = self.run_build_script()

        self.assertEqual(0, result.returncode, result.stderr)
        self.assertIsNotNone(docker_args)
        self.assertEqual("build", docker_args[0])
        self.assertIn(f"id=hf_token,src={token_file}", docker_args)
        model_info = json.loads(
            (LEGACY_MODEL_PATH / "data" / "model_info.json").read_text(encoding="utf-8")
        )
        self.assertIn(f"heartwisehub/pacs-ai-deeprv:{model_info['version']}", docker_args)
        self.assertNotIn("heartwisehub/pacs-ai-deeprv:latest", docker_args)
        self.assertEqual(str(LEGACY_MODEL_PATH), docker_args[-1])

    def test_legacy_latest_alias_is_explicit(self):
        result, docker_args, _ = self.run_build_script(publish_latest=True)

        self.assertEqual(0, result.returncode, result.stderr)
        self.assertIn("heartwisehub/pacs-ai-deeprv:latest", docker_args)

    def test_provenance_aware_build_is_routed_to_release_command(self):
        result, docker_args, _ = self.run_build_script(model_path=DEEPCORO_SYNTAX_PATH)

        self.assertNotEqual(0, result.returncode)
        self.assertIn("scripts/release-model.py", result.stderr)
        self.assertIsNone(docker_args)

    GOOD_DEPRECATION = {"since": "2026-12-29", "replacedBy": "Newer", "reason": "Replaced by Newer."}

    def model_copy(self, root: Path, name: str, changes=None, text=None) -> Path:
        """A copy of the legacy model's Dockerfile and manifest under ``root``, with top-level manifest ``changes``,
        or with ``text`` as the whole manifest file."""
        model = root / name
        (model / "data").mkdir(parents=True)
        (model / "Dockerfile").write_text((LEGACY_MODEL_PATH / "Dockerfile").read_text(encoding="utf-8"), encoding="utf-8")
        manifest = json.loads((LEGACY_MODEL_PATH / "data" / "model_info.json").read_text(encoding="utf-8"))
        manifest.update(changes or {})
        (model / "data" / "model_info.json").write_text(text if text is not None else json.dumps(manifest), encoding="utf-8")
        return model

    def models_root(self) -> Path:
        temp_dir = tempfile.TemporaryDirectory()
        self.addCleanup(temp_dir.cleanup)
        root = Path(temp_dir.name) / "models"
        root.mkdir()
        return root

    INVALID_MANIFESTS = (
        ({"deprecated": None}, "leave it out"),
        ({"deprecated": True}, "must be an object"),
        ({"deprecated": {}}, "non-empty text"),
        ({"deprecated": {"since": "2026-02-30", "replacedBy": "", "reason": 3}}, "non-empty text"),
        ({"deprecated": {**GOOD_DEPRECATION, "since": "2026-02-30"}}, "YYYY-MM-DD"),
        ({"Deprecated": GOOD_DEPRECATION}, "not a manifest key"),
        ({"isDeprecated": True}, "not a manifest key"),
    )

    def test_a_deprecated_model_is_not_built_unless_forced(self):
        model = self.model_copy(self.models_root(), "Legacy", {"deprecated": self.GOOD_DEPRECATION})
        result, docker_args, _ = self.run_build_script(model_path=model)
        self.assertNotEqual(0, result.returncode)
        self.assertIn("Legacy is deprecated since 2026-12-29 (replaced by Newer)", result.stderr)
        self.assertIn("--allow-deprecated", result.stderr)
        self.assertIsNone(docker_args)
        result, docker_args, _ = self.run_build_script(model_path=model, extra=("--allow-deprecated",))
        self.assertEqual(0, result.returncode, result.stderr)
        self.assertEqual("build", docker_args[0])
        self.assertIn("deployed anyway", result.stderr)

    def test_an_invalid_deprecation_is_never_deployed_and_never_forced(self):
        """null, a malformed entry and a misspelled key: refused with and without --allow-deprecated, and the message
        does not offer the flag."""
        for changes, message in self.INVALID_MANIFESTS:
            for extra in ((), ("--allow-deprecated",)):
                with self.subTest(changes=changes, extra=extra):
                    model = self.model_copy(self.models_root(), "Legacy", changes)
                    result, docker_args, _ = self.run_build_script(model_path=model, extra=extra)
                    self.assertNotEqual(0, result.returncode)
                    self.assertIn(message, result.stderr)
                    self.assertIn("not built, pushed or registered", result.stderr)
                    self.assertNotIn("Give --allow-deprecated", result.stderr)
                    self.assertNotIn("deployed anyway", result.stderr)
                    self.assertIsNone(docker_args)

    def test_a_manifest_that_is_not_json_is_not_built_even_with_name_and_version_given(self):
        model = self.model_copy(self.models_root(), "Legacy", text='{"modelName": "Legacy", ')
        for extra in (("1.6.4", "--name", "Legacy"), ("1.6.4", "--name", "Legacy", "--allow-deprecated")):
            with self.subTest(extra):
                result, docker_args, _ = self.run_build_script(model_path=model, extra=extra)
                self.assertNotEqual(0, result.returncode)
                self.assertIn("Invalid JSON", result.stderr)
                self.assertIsNone(docker_args)

    def test_register_only_refuses_a_deprecated_model(self):
        model = self.model_copy(self.models_root(), "Legacy", {"deprecated": self.GOOD_DEPRECATION})
        result, docker_args, _ = self.run_build_script(model_path=model, extra=("--register-only",))
        self.assertNotEqual(0, result.returncode)
        self.assertIn("Legacy is deprecated since 2026-12-29", result.stderr)
        self.assertIsNone(docker_args)

    def test_the_legacy_cathef_is_refused(self):
        result, docker_args, _ = self.run_build_script(model_path=REPO_ROOT / "inference-models" / "CATH-EF")
        self.assertNotEqual(0, result.returncode)
        self.assertIn("CATH-EF is deprecated since 2026-12-29 (replaced by CathEF-CLIP)", result.stderr)
        self.assertIsNone(docker_args)

    def test_all_skips_a_deprecated_model_and_builds_the_others(self):
        root = self.models_root()
        self.model_copy(root, "Current")
        self.model_copy(root, "Legacy", {"deprecated": self.GOOD_DEPRECATION})
        result, builds = self.run_all(root)
        self.assertEqual(0, result.returncode, result.stderr)
        self.assertIn("Skipping Legacy (deprecated", result.stderr)
        self.assertEqual([str(root / "Current")], [build[-1] for build in builds])
        self.assertIn("Deployed: 1 (Current)", result.stdout)
        self.assertIn("Skipped:  1 (Legacy)", result.stdout)
        # Forced: both are built.
        result, builds = self.run_all(root, "--allow-deprecated")
        self.assertEqual(0, result.returncode, result.stderr)
        self.assertEqual([str(root / "Current"), str(root / "Legacy")], [build[-1] for build in builds])

    def test_all_fails_on_an_invalid_deprecation_instead_of_skipping_it(self):
        for changes, message in self.INVALID_MANIFESTS:
            for extra in ((), ("--allow-deprecated",)):
                with self.subTest(changes=changes, extra=extra):
                    root = self.models_root()
                    self.model_copy(root, "Current")
                    self.model_copy(root, "Broken", changes)
                    self.model_copy(root, "Legacy", {"deprecated": self.GOOD_DEPRECATION})
                    result, builds = self.run_all(root, *extra)
                    self.assertEqual(1, result.returncode, result.stderr)
                    self.assertIn(message, result.stderr)
                    self.assertNotIn("Skipping Broken", result.stderr)
                    self.assertIn("(Broken)", result.stderr)  # the Failed line of the summary
                    built = [Path(build[-1]).name for build in builds]
                    self.assertNotIn("Broken", built)
                    self.assertIn("Current", built)  # the batch goes on with the other models

    def test_all_reports_a_failing_model_beside_a_skipped_one(self):
        root = self.models_root()
        self.model_copy(root, "Legacy", {"deprecated": self.GOOD_DEPRECATION})
        self.model_copy(root, "Unreadable", text="not json")
        result, builds = self.run_all(root)
        self.assertEqual(1, result.returncode)
        self.assertIn("Skipping Legacy (deprecated", result.stderr)
        self.assertIn("Failed:   1 (Unreadable)", result.stderr)
        self.assertEqual([], builds)

    def run_all(self, models_root, *extra):
        """--all --build-only over ``models_root``: the result and every `docker` call, in order."""
        temp_dir = tempfile.TemporaryDirectory()
        self.addCleanup(temp_dir.cleanup)
        root = Path(temp_dir.name)
        fake_bin = root / "bin"
        fake_bin.mkdir()
        docker_log = root / "docker.jsonl"
        fake_docker = fake_bin / "docker"
        fake_docker.write_text(
            "#!/usr/bin/env python3\nimport json, os, sys\n"
            "open(os.environ['FAKE_DOCKER_LOG'], 'a', encoding='utf-8').write(json.dumps(sys.argv[1:]) + '\\n')\n",
            encoding="utf-8",
        )
        fake_docker.chmod(0o755)
        env_file = root / ".env.deploy"
        env_file.write_text("DOCKERHUB_USER=heartwisehub\n", encoding="utf-8")
        token_file = root / "hf_token.txt"
        token_file.write_text("test-token\n", encoding="utf-8")
        environment = os.environ.copy()
        environment.update({"DEPLOY_ENV_FILE": str(env_file), "FAKE_DOCKER_LOG": str(docker_log),
                            "PATH": f"{fake_bin}:{environment['PATH']}", "MODELS_ROOT": str(models_root)})
        result = subprocess.run(
            [str(SCRIPT_PATH), "--all", "--build-only", "--hf-token-file", str(token_file), *extra],
            cwd=REPO_ROOT, env=environment, text=True, capture_output=True, check=False)
        calls = [json.loads(line) for line in docker_log.read_text(encoding="utf-8").splitlines()] if docker_log.exists() else []
        return result, [call for call in calls if call and call[0] == "build"]


if __name__ == "__main__":
    unittest.main()
