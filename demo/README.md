# vendorseal demos

Both recordings use [pgxtutorial](https://github.com/henvic/pgxtutorial) to
review the [pgtools v0.2.0 → v0.3.0 upgrade][upgrade]. Each starts with
v0.2.0 in `HEAD` and compares it with the updated code in the working tree.

## Browser review with Codex

[Watch the browser demo (2:00)](https://github.com/user-attachments/assets/717e7c16-4756-4e6c-90a0-9790dafb020e) · [English subtitles](vendorseal.en.srt)

The browser demo also upgrades `golang.org/x/net` from v0.62.0 to v0.64.0.

```sh
go get github.com/henvic/pgtools@v0.3.0 golang.org/x/net@v0.64.0
vendorseal
```

At **0:22**, vendorseal shows 32 changed files across five modules. Switch
to **All modules** to browse all 79 dependencies.

At **0:27**, open [`sqltest/quick.go`][quick] in pgtools. The new `Quick`
helper sets `Force: true`, so it can drop and recreate an existing PostgreSQL
database. We leave this question on line 23.

> Could two independent tests running in parallel drop each other’s test database?

At **0:41**, select pgtools and `golang.org/x/text` for AI review. Codex
reviews four files across the two modules. Follow the runs under **Agents**,
then compare the three pgtools findings with the note.

At **1:05**, one finding gives us a concrete example. [`SQLTestName`][names]
strips hyphens, so `TestSQL/read-only` and `TestSQL/readonly` both become
`testsql__readonly`. On the same server, the two tests could try to recreate
the same database. We leave this finding open.

| Time | What to check |
| --- | --- |
| 1:17 | In `x/text`, [`ParseAcceptLanguage`][parse] adds the counts of hyphens and underscores before checking the limit. Click **Resolve** on the note. |
| 1:32 | In **Capabilities**, expand the Capslock call path from `pgx.Connect` to `os.LookupEnv` to see where pgx reads connection settings. |
| 1:46 | An earlier govulncheck scan shows the fix for `x/net` in v0.64.0. The upgraded working tree had no govulncheck findings in this review. |
| 1:51 | In **Findings**, choose **Export review** → **Copy Markdown** to share the open notes in a pull request. |

## Terminal scan with Ollama

[Watch the terminal demo (0:21)](https://github.com/user-attachments/assets/7cc70eb4-6528-4dd2-b0a0-2bc60f2b4145) · [Replay on asciinema](https://asciinema.org/a/1277783)

The terminal demo upgrades only pgtools. Ollama runs `qwen2.5-coder:14b`
locally.

```sh
vendorseal scan --provider ollama --model qwen2.5-coder:14b
```

Findings appear as each batch finishes. The first points to the same
`Force: true` setting in `quick.go`. The recorded scan ends with this summary.

```text
Files: 3 changed, 3 reviewed, 0 excluded
Findings: 4 · Red flags: 0
```

[upgrade]: https://github.com/henvic/pgtools/compare/v0.2.0...v0.3.0
[quick]: https://github.com/henvic/pgtools/blob/v0.3.0/sqltest/quick.go#L20-L26
[names]: https://github.com/henvic/pgtools/blob/v0.3.0/sqltest/sqltest.go#L304-L323
[parse]: https://github.com/golang/text/blob/v0.44.0/language/parse.go#L171
