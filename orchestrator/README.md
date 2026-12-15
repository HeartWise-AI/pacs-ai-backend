# Orchestrator

AI Agent Ochestrator to call medical models and websearch

## Local Development

Setup the .env file first

- `cp .env.example .env`

- Update necessary keys in `.env`
- Set `ORCHESTRATOR_SERVICE_CREDENTIAL`. Every route requires it in the `X-Orchestrator-Service-Credential` header and answers 401 while it is unset.
- Model tools call only `API_BASE_URL`; callers cannot choose the callback URL.
- The host Docker socket is not mounted. To discover model containers, set `DOCKER_HOST` to a read-only Docker API proxy; without it only the static tools load.

Run:
- `cd pacs-ai-backend/orchestrator`
- `docker compose build` or `docker compose build --no-cache` to force rebuild
- `docker compose up -d`

Check if the application is running:
- `docker compose logs orchestrator -f`