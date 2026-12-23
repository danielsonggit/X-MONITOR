# x-monitor

`x-monitor` is a modular Go service that monitors selected public X accounts
via configurable providers (`fxtwitter` HTTP API or locally authenticated `grok` CLI)
and sends new posts directly to Telegram.

The primary documentation is available in
[README.zh-CN.md](README.zh-CN.md).

Key properties:

- in-process scheduling every two hours with gocron, not Linux cron;
- switchable data providers (`[monitor].provider = "fxtwitter" | "grok"`);
- canonical X status URL deduplication in SQLite;
- transactional Telegram outbox with leases and retries;
- first-run and downtime recovery windows;
- no Codex runtime or local LLM required.

Quick verification:

```bash
go test ./...
go test -race ./...
go vet ./...
go build ./cmd/x-monitor
```

End-to-end operation requires a Telegram Bot token (and a working Grok CLI login
only when `[monitor].provider = "grok"`).
