"""utils/private_log.py: one source, the same file in every model that uses it, and in use in the template of the next model."""

import os
import subprocess
import sys
import unittest
from pathlib import Path

REPOSITORY_ROOT = Path(__file__).resolve().parents[2]
CANONICAL = REPOSITORY_ROOT / "inference-model-template" / "utils" / "private_log.py"
MODELS = REPOSITORY_ROOT / "inference-models"
USERS = ("DeepCORO-JEPA", "DeepCoro_CLIP/generic", "DeepCoro_CLIP/cardio_syntax")


class PrivateLogCopiesTest(unittest.TestCase):
    def test_copies_are_identical_to_the_template(self):
        self.assertEqual({p.parents[1] for p in MODELS.glob("**/utils/private_log.py")}, {MODELS / m for m in USERS})
        for model in USERS:
            with self.subTest(model=model):
                self.assertEqual((MODELS / model / "utils" / "private_log.py").read_bytes(), CANONICAL.read_bytes())

    def test_every_model_with_it_covers_its_answers_and_runs_the_shared_tests(self):
        for model in USERS:
            with self.subTest(model=model):
                self.assertIn("\ninstall_private_errors(app)\n", (MODELS / model / "main.py").read_text(encoding="utf-8"))
                self.assertIn("from private_log_suite import *", (MODELS / model / "tests" / "test_private_logs.py").read_text(encoding="utf-8"))

    def test_ci_and_the_release_check_compare_the_copies(self):
        workflow = (REPOSITORY_ROOT / ".github/workflows/model-resource-contract.yml").read_text(encoding="utf-8")
        for test in ("test_private_log_copies", "test_coronary_report_copies"):
            self.assertIn(f"          scripts.tests.{test}\n", workflow)
            self.assertEqual(workflow.count(f'- "scripts/tests/{test}.py"'), 2)  # pull requests and master
        self.assertIn('"utils/private_log.py"', (REPOSITORY_ROOT / "scripts/verify-model.py").read_text(encoding="utf-8"))

    def test_nginx_of_the_template_logs_no_request(self):
        def logs(folder):
            text = (folder / "nginx.conf").read_text(encoding="utf-8")
            return [line.strip() for line in text.splitlines() if line.strip().startswith(("access_log", "error_log"))]
        self.assertEqual(len(logs(CANONICAL.parents[1])), 3)
        for model in USERS:
            self.assertEqual(logs(MODELS / model), logs(CANONICAL.parents[1]))

    def test_the_template_answers_and_logs_no_error_text(self):
        """An error of the load, of a handler, of a middleware, and a mode without a handler, through the ASGI interface of main.py."""
        done = subprocess.run([sys.executable, "-c", TEMPLATE], cwd=CANONICAL.parents[1], capture_output=True, text=True,
                              env={**os.environ, "PYTHONDONTWRITEBYTECODE": "1"})
        self.assertEqual(done.returncode, 0, done.stderr)
        self.assertNotIn("SENTINEL", done.stdout + done.stderr)
        self.assertEqual([line for line in done.stdout.splitlines() if line.startswith("answer")], [
            "answer 500 MODEL_ERROR", "answer 500 PROCESSING_ERROR", "answer 500 PROCESSING_ERROR", "answer 500 PROCESSING_ERROR",
            "answer 422 INVALID_REQUEST", "answer 501 OUTPUT_MODE_NOT_IMPLEMENTED", "answer 400 UNSUPPORTED_OUTPUT_MODE"])


# Without httpx, which the job does not install.
TEMPLATE = """
import asyncio, json, main
Service = type(main.PredictionService)
async def leak(self, request): raise ValueError('SENTINEL')
async def missing(self, request): return getattr(object(), 'SENTINEL')
async def ask(request, **more):
    sent = []
    async def receive(): return {'type': 'http.request', 'body': json.dumps(request).encode()}
    async def send(message): sent.append(message)
    scope = {'type': 'http', 'asgi': {'version': '3.0'}, 'http_version': '1.1', 'method': 'POST', 'path': '/inference/predict', 'raw_path': b'',
             'query_string': b'', 'root_path': '', 'scheme': 'http', 'server': ('x', 80), 'client': ('x', 1),
             'headers': [(b'content-type', b'application/json')], **more}
    try:
        await main.app(scope, receive, send)
    except ValueError:
        pass  # raised again for the server, once answered
    body = b''.join(m.get('body', b'') for m in sent)
    assert b'SENTINEL' not in body, body
    print('answer', sent[0]['status'], json.loads(body)['errorCode'])
def load(self, config): raise ValueError('SENTINEL')
good, request = Service.load_model, {'outputMode': 'JSON'}
Service.supported_output_modes = ['JSON', 'HTML']
Service.load_model = load; asyncio.run(ask(request))
Service.load_model = good
Service._handle_json_output = leak; asyncio.run(ask(request))
Service._handle_json_output = missing; asyncio.run(ask(request))
answer = main.JsonPredictionResponse
main.JsonPredictionResponse = lambda **k: load(None, None)
async def empty(self, request): return {}
Service._handle_json_output = empty; asyncio.run(ask(request))
main.JsonPredictionResponse = answer
asyncio.run(ask({'outputMode': {'x': 'SENTINEL'}}))
asyncio.run(ask({'outputMode': 'HTML'}))
asyncio.run(ask({'outputMode': 'SENTINEL'}))
"""


if __name__ == "__main__":
    unittest.main()
