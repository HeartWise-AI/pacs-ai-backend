# Chat streaming

The viewer sends a question with an id it made (`turn_id`), gets an answer at once, and follows the steps and the final
answer on a WebSocket. The turn runs in the chat backend (cardio-agent `medical-agent`) and does not stop when the page
leaves. This is the gateway part. Request and response shapes are in `openapi.json`.

## Switch

`CHAT_STREAMING_ENABLED` (default `false`). Off: the three routes below answer 404 and a `turn_id` sent with a question
is ignored, as before. On, it needs a chat backend with turns, `CHAT_FEEDBACK_SERVICE_TOKEN` (the owner check uses the
chat history route) and the nginx location of the socket (`nginx/default.conf`).

| Variable | Default | Bounds |
|---|---|---|
| `CHAT_STREAM_ALLOWED_ORIGINS` | none | origins accepted besides the API's own host, comma separated |
| `CHAT_STREAM_MAX_PER_USER` | 6 | open sockets of one user in one workspace |
| `CHAT_STREAM_MAX_PER_THREAD` | 3 | open sockets of one user on one thread |
| `CHAT_STREAM_MAX_UNAUTHENTICATED` | 100 | sockets of the server still waiting for sign-in |

## Routes under /v1/orchestrator/threads/{threadID}

- `POST /chat` with `turn_id` (lowercase UUID): 202 when the chat backend started the turn, 200 when it already had it.
  Its JSON is `data` of the usual response envelope, unchanged. An older chat backend answers the question itself: 200
  with the ordinary answer and no `turn_id` in `data`. Without `turn_id` nothing changes.
- `GET /turns/{turnID}` and `POST /turns/{turnID}/cancel`: the chat backend's status and JSON, same envelope.
- `GET /stream`: the socket. Its frames have no envelope.

A 401 of the chat backend becomes 502 on the HTTP routes: the session was just accepted here, and the viewer signs the
user out on a 401.

## The socket

The API takes its session from the `Authorization` header, which a browser cannot set on a WebSocket. A browser therefore
sends `{"type":"auth","token":"…"}` as its first frame, within 5 s. The token goes through the same guards as the header
(session, then policies). It is not put in the URL or in `Sec-WebSocket-Protocol`, which proxies may log.

| Checked | Client with the header | Browser |
|---|---|---|
| Switch, thread id, Origin, server stopping | before the upgrade | before the upgrade |
| Session, workspace, policies, thread owner, limits | before the upgrade, HTTP status | after the auth frame, close code; nothing reaches the chat backend's socket before |

Then one socket to the chat backend per client socket, with the bearer token, `X-Service-Token` and `user_id` and
`tenant_id` in the query, like the progress route. Frames pass unchanged. From the client only `resume` passes, at most
4 KiB each and 30 a minute; from the chat backend at most 2 MiB each. The socket cannot start a turn, so the chat
backend's limit on questions holds.

Close codes of the chat backend pass through with their reason. The gateway itself uses:

| Code | When |
|---|---|
| 4400 | frame of another type, with other fields, too large or binary |
| 4401 | no valid sign-in within 5 s, or the session ended since (checked every minute, without extending it) |
| 4403 | policies not accepted, or the chat backend refused the handshake |
| 4404 | the thread is not this user's in this workspace |
| 4429 | too many sockets or resumes |
| 1009 | the chat backend sent more than 2 MiB in one frame: read the messages instead |
| 1012 | api-pacs or the chat backend restarts, or is unreachable: reconnect and resume |

Both sides are pinged every 25 s; no pong for 15 s ends the socket. With the switch on, SIGTERM closes the sockets with
1012 before the server stops (at most 5 s).

## Logs

One line per turn started (`chat turn: started`) or sent again (`chat turn: repeated`), one per socket closed (thread,
turn, who ended it, code, frames, bytes, duration). Never a frame, a close reason or a token.

The AI usage log (MedLog) entry of a turn is not written here. The chat backend writes it, as run `chat-<answer id>`,
with event ids derived from the answer id (see `medlog.md`). The answer id is derived from the thread and the `turn_id`,
so a turn has one entry however often it is sent. An entry written here would count every turn twice.
