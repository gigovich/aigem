# Hand-off: ChatGPT subscription model listing (2026-11-30)

## Done (commit 261ac86 on main, deployed)

- `llm.ListCodexModels` lists models from `{codex base}/codex/models?client_version=0.172.0`.
- `auth.ProviderModels` uses it for ChatGPT OAuth; falls back to the built-in allow-list on
  error or empty result (logs a warning).
- `openResponses` no longer refuses models outside the allow-list.
- Tests pass; 1 review cycle done.

## Open

1. Live check: open the OpenAI model list in the web UI. Only `gpt-5.6-sol/terra/luna` shown means
   the call failed: `journalctl --user -u aigem-web | grep "could not list the ChatGPT"`.
2. Decision: with `OPENAI_API_KEY` set and OAuth stored, models outside the allow-list route to
   the API key (`internal/auth/auth.go` `credentialFrom`). Option: OAuth always wins when stored.
3. Decision: every `openai/*` model now shows as usable under OAuth; unsupported ones fail on the
   first message.
4. `codexClientVersion` is hardcoded; bump it from time to time.
