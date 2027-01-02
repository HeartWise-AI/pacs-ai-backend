# Chat streaming

The viewer sends a question with an id it made (`turn_id`), gets an answer at once, and follows the steps and the final
answer on a WebSocket. The turn runs in the chat backend (cardio-agent `medical-agent`) and does not stop when the page
leaves. This is the gateway part. Request and response shapes are in `openapi.json`.

## Switch

`CHAT_STREAMING_ENABLED` (default `false`). Off: the three routes below answer 404 and a `turn_id` sent with a question
is ignored, as before. On, it needs a chat backend with turns, `CHAT_FEEDBACK_SERVICE_TOKEN` and the nginx location of
the socket (`nginx/default.conf`).

| Variable | Default | Bounds |
|---|---|---|
| `CHAT_STREAM_ALLOWED_ORIGINS` | none | origins accepted besides the API's own host, comma separated |
| `CHAT_STREAM_MAX_PER_USER` | 6 | open sockets of one user in one workspace |
| `CHAT_STREAM_MAX_PER_THREAD` | 3 | open sockets of one user on one thread |
| `CHAT_STREAM_MAX_UNAUTHENTICATED` | 100 | sockets of the server still waiting for sign-in |
| `CHAT_STREAM_MAX_UNAUTHENTICATED_PER_IP` | 20 | the same, from one client address |

The client address is the one nginx names in `X-Real-IP`, only when nginx is in `REGISTRATION_TRUSTED_PROXY_CIDRS`, as for
the sign-in limits. Without that setting all clients behind nginx count as one address.

## Routes under /v1/orchestrator/threads/{threadID}

- `POST /chat` with `turn_id` (8 to 64 letters, digits, `-` or `_`, new for each question; a UUID fits): 202 when the chat backend started the turn, 200 when it already had it.
  Its JSON is `data` of the usual response envelope, unchanged. An older chat backend answers the question itself: 200
  with the ordinary answer and no `turn_id` in `data`. Without `turn_id` nothing changes.
  409 while another answer of the conversation is written: `errorCode` is `chat_turn_in_progress` and `data` is the chat
  backend's `detail`, unchanged: `{"code":"turn_running","message":"…","turn_id":"…"}`. `turn_id` is the turn to follow,
  null when that question was sent without one. Another `code` comes with other fields.
- `GET /turns/{turnID}` and `POST /turns/{turnID}/cancel`: the chat backend's status and JSON, same envelope. A stop
  answers 202.
- `GET /stream`: the socket. Its frames have no envelope.

A 401 of the chat backend becomes 502 on the HTTP routes: the session was just accepted here, and the viewer signs the
user out on a 401.

## The socket

The API takes its session from the `Authorization` header, which a browser cannot set on a WebSocket. A browser therefore
sends `{"type":"auth","token":"…"}` as its first frame, within 5 s. The token goes through the same guards as the header
(session, then policies). It is not put in the URL or in `Sec-WebSocket-Protocol`, which proxies may log. Then the client
sends `{"type":"resume","turn_id":"…","after":0}`; both frames can be sent at once. The gateway sets no deadline for
the resume. One socket follows one turn: the chat backend answers the first resume, ignores what comes after it, and
closes with 1000 when the turn has ended. The next question needs a new socket.

Both frames are text, with exactly these names in this letter case and no other. `after` is a whole number, never null; it
can be left out.

| Checked | Client with the header | Browser |
|---|---|---|
| Switch, thread id, Origin, server stopping | before the upgrade | before the upgrade |
| Session, workspace, policies, limits per user | before the upgrade, HTTP status | after the auth frame, close code |
| Conversation of this user | on the first resume, close code | on the first resume, close code |
| Session, workspace, policies again | on every resume and every 15 s | on every resume and every 15 s |

The owner check is `GET /chat/{threadID}/turns/{turn_id}` of the chat backend: 404 for anyone else's conversation. Nothing
reaches the chat backend's socket before it. The repeated checks are the ones of any HTTP request, except that they do not
extend the session: a user who is suspended, deleted, given another role or a new password loses the socket within 15 s.
No permission of a custom role applies to the chat routes, so none is checked here. While the session store does not answer,
a resume is refused with 1012, and an idle socket is closed with 1012 after four checks without an answer.

There is one socket to the chat backend per client socket, with the bearer token, `X-Service-Token` and `user_id` and
`tenant_id` in the query, like the progress route. Frames pass unchanged. From the client only `resume` passes, at most
4 KiB each and 30 a minute; from the chat backend at most 2 MiB each. The socket cannot start a turn, so the chat
backend's limit on questions holds.

Close codes of the chat backend pass through with their reason. The gateway itself uses:

| Code | When |
|---|---|
| 4400 | frame of another type, with other fields or letter case, too large or binary, also as the first frame |
| 4401 | no valid sign-in within 5 s, a resume before it, or the session ended or was revoked since |
| 4403 | policies not accepted, also when they change while the socket is open; or refused by the chat backend |
| 4404 | the conversation is not this user's in this workspace |
| 4409 | the owner check answered 409: the case session has ended |
| 4429 | too many sockets of this user, too many resumes, or the chat backend's rate limit |
| 1009 | the chat backend sent more than 2 MiB in one frame: read the messages instead |
| 1012 | api-pacs or the chat backend restarts, is unreachable or closed without a code: reconnect and resume |

Both sides are pinged every 25 s; no pong for 15 s ends the socket. With the switch on, SIGTERM closes the sockets with
1012 before the server stops (at most 5 s). A client that does not answer a close frame within 1 s is cut off.

## Logs

One line per turn started (`chat turn: started`) or sent again (`chat turn: repeated`), one per socket closed (thread,
turn, who ended it, code, frames, bytes, duration). Never a frame, a close reason or a token.

The AI usage log (MedLog) entry of a turn is not written here. The chat backend writes it, as run `chat-<answer id>`,
with event ids derived from the answer id (see `medlog.md`). The answer id is derived from the thread and the `turn_id`,
so a turn has one entry however often it is sent. An entry written here would count every turn twice.
