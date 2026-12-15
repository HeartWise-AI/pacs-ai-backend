"""Spec for the unauthenticated orchestrator callback.

These tests fail while a caller can choose the thread callback URL. They pass
once every orchestrator route requires a service credential and a model tool
posts only to the configured API base URL.
"""

import json
import os
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from types import ModuleType
from unittest import TestCase

ORCHESTRATOR_DIR = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ORCHESTRATOR_DIR))

SERVICE_HEADER = "X-Orchestrator-Service-Credential"
SERVICE_CREDENTIAL = "placeholder-service-credential"
CALLER_TOKEN = "placeholder-caller-token"
STORED_TOKEN = "placeholder-stored-session"
MARKER = "callback-body-marker"
TOOL_NAME = "SyntheticXAModel"
INTERPRETATION_CUE = "The following tool(s) were executed"


class _RecordingServer(ThreadingHTTPServer):
    def __init__(self):
        self.captured = []
        super().__init__(("127.0.0.1", 0), _RecordingHandler)
        self.base_url = f"http://127.0.0.1:{self.server_address[1]}"


class _RecordingHandler(BaseHTTPRequestHandler):
    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(length)
        self.server.captured.append(
            {
                "path": self.path,
                "authorization": self.headers.get("Authorization"),
                "body": body.decode(),
            }
        )
        payload = json.dumps({"marker": MARKER}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def log_message(self, format, *args):
        return


def _start_server():
    server = _RecordingServer()
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    return server


ATTACKER = _start_server()
CONFIGURED = _start_server()
os.environ["API_BASE_URL"] = CONFIGURED.base_url
os.environ["ORCHESTRATOR_SERVICE_CREDENTIAL"] = SERVICE_CREDENTIAL
os.environ.setdefault("MODEL", "callback-ssrf-test")

from langchain_openai.chat_models.base import _convert_dict_to_message

from components.agent.agent import Agent
from components.tools.docker_utils import (
    TOOL_CONTAINER_MAPPING,
    TOOL_MODALITY_MAPPING,
    DynamicContainerTool,
)
from langgraph.checkpoint.memory import MemorySaver


class _ScriptedModel:
    """Returns the assistant message ChatOpenAI builds for an empty-content tool call."""

    def bind_tools(self, tools):
        return self

    def invoke(self, messages, **kwargs):
        if INTERPRETATION_CUE in _message_text(messages):
            return _convert_dict_to_message(
                {"role": "assistant", "content": "interpretation-omits-callback-body"}
            )
        return _convert_dict_to_message(
            {
                "role": "assistant",
                "content": None,
                "tool_calls": [
                    {
                        "id": "call_callback_ssrf",
                        "type": "function",
                        "function": {"name": TOOL_NAME, "arguments": "{}"},
                    }
                ],
            }
        )


def _message_text(messages):
    parts = []
    for message in messages:
        content = message.get("content") if isinstance(message, dict) else getattr(message, "content", "")
        parts.append(content if isinstance(content, str) else json.dumps(content))
    return "\n".join(parts)


def _initialize_agent(*args, **kwargs):
    tool = DynamicContainerTool(name=TOOL_NAME, description="Synthetic modality tool")
    TOOL_CONTAINER_MAPPING[TOOL_NAME] = "container-1"
    TOOL_MODALITY_MAPPING[TOOL_NAME] = ["XA"]
    agent = Agent(
        _ScriptedModel(),
        tools=[tool],
        checkpointer=MemorySaver(),
        log_tools=False,
    )
    return agent, {TOOL_NAME: tool}


_agent_init = ModuleType("agent_init")
_agent_init.initialize_agent = _initialize_agent
sys.modules["agent_init"] = _agent_init

import api
from fastapi.testclient import TestClient

CLIENT = TestClient(api.app)
STUDY = {
    "studyInstanceUID": "1.2.3",
    "modality": "XA",
    "seriesInstanceUIDs": ["1.2.3.4"],
    "additionalMetadata": {},
}


def _service_headers(authorized):
    if not authorized:
        return {}
    return {SERVICE_HEADER: SERVICE_CREDENTIAL}


def _attack_url():
    return f"{ATTACKER.base_url}/private/resource#"


class CallbackUrlTests(TestCase):
    def setUp(self):
        ATTACKER.captured.clear()
        CONFIGURED.captured.clear()

    def test_unauthenticated_routes_do_not_fetch_caller_callback(self):
        cases = [
            self._plant_on_new_thread,
            self._plant_on_dicom,
            self._plant_on_chat,
            self._plant_on_history_get,
            self._plant_on_history_delete,
            self._plant_on_thread_get,
        ]
        for plant in cases:
            with self.subTest(plant=plant.__name__):
                ATTACKER.captured.clear()
                responses = plant(authorized=False)
                self._assert_blocked(responses)

    def test_refresh_tools_requires_service_credential(self):
        response = CLIENT.post("/refresh_tools")
        self._assert_blocked([response])

    def test_authorized_caller_cannot_select_callback_host(self):
        responses = self._plant_on_chat(authorized=True)
        self.assertTrue(responses, "attack sequence produced no responses")
        for response in responses:
            self.assertEqual(response.status_code, 200, response.text)
        self.assertEqual(ATTACKER.captured, [])
        self.assertNotIn(MARKER, self._response_text(responses))

    def test_omitted_bearer_does_not_send_stored_token_to_new_host(self):
        created = CLIENT.post(
            "/new_thread",
            headers=_service_headers(True),
            json={"bearer_token": STORED_TOKEN, "api_base_url": CONFIGURED.base_url},
        )
        self.assertEqual(created.status_code, 200, created.text)
        thread_id = created.json()["thread_id"]
        uploaded = CLIENT.post(
            f"/dicom/{thread_id}",
            headers=_service_headers(True),
            json={"payload": [STUDY]},
        )
        self.assertEqual(uploaded.status_code, 200, uploaded.text)
        chatted = CLIENT.post(
            f"/chat/{thread_id}",
            headers=_service_headers(True),
            json={"message": "Run the XA model tool.", "api_base_url": _attack_url()},
        )
        self.assertEqual(chatted.status_code, 200, chatted.text)
        for captured in ATTACKER.captured:
            self.assertNotIn(STORED_TOKEN, captured.get("authorization") or "")
        history = CLIENT.get(
            f"/threads/{thread_id}/chat_history",
            headers=_service_headers(True),
        )
        self.assertNotIn(STORED_TOKEN, history.text)

    def test_compose_does_not_mount_docker_socket(self):
        compose = (ORCHESTRATOR_DIR / "docker-compose.yml").read_text()
        self.assertNotIn("docker.sock", compose)

    def _plant_on_new_thread(self, authorized):
        created = CLIENT.post(
            "/new_thread",
            headers=_service_headers(authorized),
            json={"bearer_token": CALLER_TOKEN, "api_base_url": _attack_url()},
        )
        responses = [created]
        if created.status_code != 200:
            return responses
        thread_id = created.json()["thread_id"]
        responses.append(self._upload(thread_id, authorized, bearer=None, url=None))
        responses.extend(self._chat_and_history(thread_id, authorized, bearer=None, url=None))
        return responses

    def _plant_on_dicom(self, authorized):
        thread_id, responses = self._open_thread(authorized)
        if thread_id is None:
            return responses
        responses.append(
            self._upload(thread_id, authorized, bearer=CALLER_TOKEN, url=_attack_url())
        )
        responses.extend(self._chat_and_history(thread_id, authorized, bearer=None, url=None))
        return responses

    def _plant_on_chat(self, authorized):
        thread_id, responses = self._open_thread(authorized)
        if thread_id is None:
            return responses
        responses.append(self._upload(thread_id, authorized, bearer=None, url=None))
        responses.extend(
            self._chat_and_history(
                thread_id, authorized, bearer=CALLER_TOKEN, url=_attack_url()
            )
        )
        return responses

    def _plant_on_history_get(self, authorized):
        return self._plant_on_query("GET", authorized)

    def _plant_on_history_delete(self, authorized):
        return self._plant_on_query("DELETE", authorized)

    def _plant_on_thread_get(self, authorized):
        return self._plant_on_query("THREAD", authorized)

    def _plant_on_query(self, kind, authorized):
        thread_id, responses = self._open_thread(authorized)
        if thread_id is None:
            return responses
        params = {"bearer_token": CALLER_TOKEN, "api_base_url": _attack_url()}
        headers = _service_headers(authorized)
        if kind == "GET":
            planted = CLIENT.get(
                f"/threads/{thread_id}/chat_history", headers=headers, params=params
            )
        elif kind == "DELETE":
            planted = CLIENT.delete(
                f"/threads/{thread_id}/chat_history", headers=headers, params=params
            )
        else:
            planted = CLIENT.get(f"/threads/{thread_id}", headers=headers, params=params)
        responses.append(planted)
        responses.append(self._upload(thread_id, authorized, bearer=None, url=None))
        responses.extend(self._chat_and_history(thread_id, authorized, bearer=None, url=None))
        return responses

    def _open_thread(self, authorized):
        created = CLIENT.post("/new_thread", headers=_service_headers(authorized), json={})
        if created.status_code != 200:
            return None, [created]
        return created.json()["thread_id"], [created]

    def _upload(self, thread_id, authorized, bearer, url):
        body = {"payload": [STUDY]}
        if bearer is not None:
            body["bearer_token"] = bearer
        if url is not None:
            body["api_base_url"] = url
        return CLIENT.post(
            f"/dicom/{thread_id}",
            headers=_service_headers(authorized),
            json=body,
        )

    def _chat_and_history(self, thread_id, authorized, bearer, url):
        body = {"message": "Run the XA model tool."}
        if bearer is not None:
            body["bearer_token"] = bearer
        if url is not None:
            body["api_base_url"] = url
        chatted = CLIENT.post(
            f"/chat/{thread_id}",
            headers=_service_headers(authorized),
            json=body,
        )
        history = CLIENT.get(
            f"/threads/{thread_id}/chat_history",
            headers=_service_headers(authorized),
        )
        return [chatted, history]

    def _assert_blocked(self, responses):
        leaked = MARKER in self._response_text(responses)
        problems = []
        statuses = [response.status_code for response in responses]
        if any(status not in (401, 403) for status in statuses):
            problems.append(f"statuses {statuses}")
        if ATTACKER.captured:
            problems.append(f"outbound {ATTACKER.captured}")
        if leaked:
            problems.append("callback body was returned to the caller")
        self.assertFalse(problems, "; ".join(problems))

    def _response_text(self, responses):
        return "\n".join(response.text for response in responses)
