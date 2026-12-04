# vendorseal

This is a prototype created with AI. Do not use.

Vendorseal compares the Go dependencies in a Git working tree with a base revision. It reads a checked-in `vendor/` tree directly. For a module or workspace without one, it runs `go mod vendor` or `go work vendor` in a temporary copy. Generating dependencies uses the installed Go toolchain and the user's configured module proxy and private-module settings.

## Reviewing changes

```sh
vendorseal [directory]
vendorseal -print -base HEAD -module example.org/dep [directory]
vendorseal web -no-browser [directory]
```

The first command opens the terminal UI on supported Unix terminals. Piping its output prints the review. The web command prints a reusable launch link valid until the server stops. It also opens the URL in your browser unless you pass `-no-browser`.

The web review opens in **Modules**. Each row shows the version change, dependency type, changed-file count, and lines added and deleted. Select **Changes** to bring the largest changes to the top by total lines added and deleted, **Dependency** to see direct dependencies first, or **Files** to sort by changed-file count. Select the same header again to reverse the order. Expand **Direct** or **Indirect** to see the `go.mod` declaration and a shortest package import path. Select the module name for **Why this module?**, capabilities, and files. A direct requirement in any workspace member makes the module direct. Removed modules use the base revision’s declarations and packages.

Choose **Show available updates** on **Modules** to see which dependencies have a newer release on the same module path. The check uses the versions captured in this review, including unchanged modules, regardless of the table filter or AI selection. It queries Go’s configured proxy and private-module sources in parallel. A red **Outdated** label marks modules with a confirmed newer version. Replaced modules and failed lookups appear separately. The check doesn’t build the project, edit its files, or verify that the versions work together.

When updates are available, expand **How to update dependencies** below the results to copy commands for your terminal. These commands apply to the whole module regardless of your selection. For a workspace, run them in each member module and follow the separate vendoring step if shown. Rerun `vendorseal web` with the same options to review the changes.

On a module page, **Check for newer versions** checks just that module. If a newer version is already known, it appears beside the current version without another lookup.

Import paths include project tests and declared Go tools. Vendorseal resolves packages locally from the reviewed dependencies for the host OS and architecture with cgo disabled. The first lookup computes paths for all modules on that side of the comparison. Later lookups reuse the result.

After launch, the address contains the project and page, for example `/github.com/henvic/pgxtutorial/modules` or `/github.com/henvic/pgxtutorial/files/example.org/dep/main.go?view=full`. You can copy these links, open them in another tab of the authorized browser profile, or reload a specific file, note, or line. Back and Forward restore the selected view. With the default random port, these links identify the running review. To reuse bookmarks across runs, choose the same `-port` and open the new launch link once per run.

To authorize another browser profile while reviewing, open **? → Show launch link for another browser**. This shows the same link printed at startup. Keep it private. Anyone who can reach the server and has the link can open the review.

Run `vendorseal -version` to print the installed version. In the web UI, open **?** to see the version, Go version, platform, and Git revision when available under **Build details**.

Choose **Check for updates** to contact GitHub for Vendorseal’s latest published release. Opening the dialog reads local build information. For a development build, the check shows the latest release tag so you can compare it with your checkout.

The base defaults to `HEAD`. Both interfaces accept `-base` and `-module`. Use `vendorseal web -port 8080` to choose a local port. A directory can be a module, a workspace, or a subdirectory. A symlink selects the project containing its target.

In the web UI, check the box beside a filename or select **Reviewed** above its diff or full source. Each sidebar file has one Tab stop on its filename. Use **Tab** and **Shift+Tab**, or **↓** and **↑**, to move between filenames. Press **Space** to toggle the focused file’s review mark or **Enter** to open it. The sidebar counts reviewed files in the current **Changed** or **All files** scope. Filtering by filename keeps that total visible. The checkbox above the file list marks the whole scope as reviewed, or clears its marks when fully checked. Its confirmation shows how many files will change, including any hidden by your search. Each module’s checkbox applies changes immediately to that module in the current scope, including search-hidden files. A dash means some of its files are reviewed.

Vendorseal saves your marks under `vendorseal/reviews/` in your OS user configuration directory. A mark belongs to the file path and the contents and modes on both sides of the comparison. When you reopen the review, a changed comparison starts unchecked. Restoring the exact comparison brings its mark back. Changes to other files or review notes preserve it.

To revisit a line without writing a note, click the pennant beside it in **Diff** or **Full file**. On a phone or with a keyboard, select a line number. With the comment empty, choose **Flag line** or **Remove flag**. Type a comment to switch to **Save note**. The filled pennant marks the saved line. Flagging a line leaves the file’s **Reviewed** checkbox as you set it.

In **Findings → Review notes**, each file lists its flagged lines alongside its written notes in line order. Select the gold flag to dismiss it, the line number to return to the code, or **Write note** to turn the flag into a note. Saving the note clears the flag. Canceling keeps it. The file and module filters apply to both notes and flags. Flags appear under **Open** and **All** and have their own count. Flags are private to your OS user and follow the same diff or source matching rules as review notes.

### Scanning changed dependencies in CI

Check out the revision to review and fetch its comparison base (for a pull request, typically the merge base with the target branch). Install the chosen provider’s CLI on the runner and configure its credentials as described under **Optional tools**. Set `BASE_SHA` to the comparison commit and `MODEL` to a model ID available to that account.

```sh
vendorseal scan --base "${BASE_SHA:?}" --provider codex --model "${MODEL:?}" --dry-run
vendorseal scan --base "${BASE_SHA:?}" --provider codex --model "${MODEL:?}" --format json --fail-on-red-flags > findings.json
```

The dry run uses the same file eligibility and batch limits as the scan. It reports the changed and eligible file counts, exclusions with reasons, planned provider requests, and encoded diff input bytes. That byte count excludes provider instructions and responses. Planning requires no AI credentials and sends no AI requests. Projects without a checked-in vendor tree can still fetch Go dependencies to build the comparison.

Under **Modules → Agent review**, the estimated cost updates as you select modules. The quick estimate uses changed line counts and assumes an average size for files without counts. Expand **Estimated cost** for the breakdown. Use `scan --dry-run` (`costEstimate` in JSON) for a plan based on the actual review input. The diff-based estimate counts the encoded input and review instructions for each request and assumes roughly four bytes per input token and 500–2,000 billable output tokens per request. Actual usage can fall outside this range.

For API-key reviews with an exact OpenAI, Anthropic, or Google Gemini model match, Vendorseal fetches public list prices from [Models.dev](https://models.dev/api.json). The request downloads the catalog without sending the selected model, credentials, or project data. Prices use uncached text rates and applicable per-request context tiers. Vendorseal caches the catalog in your OS user cache for 24 hours and labels older prices when a refresh fails. For CLI sign-in and Cursor Agent with a recognized model, the estimate shows the upstream model’s public API list price. For example, Codex 5.3 Extra High uses the GPT-5.3-Codex rates. This reference excludes provider fees and plan allowances and is reported as `referenceUSD` with its `referenceModel` in JSON. Automatic model selection and unmatched models show token usage.

Use `--module example.org/dep` for one exact module path. For a family of modules, repeat `--include-module` or `--exclude-module` with case-sensitive Go regular expressions. Patterns match anywhere in the module path. Anchor a prefix with `^` or an exact path with both `^` and `$`. For example, preview changed `golang.org/x` modules except `sys` and `text`:

```sh
vendorseal scan --base "${BASE_SHA:?}" --provider codex --model "${MODEL:?}" \
  --include-module '^golang\.org/x/' --exclude-module '^golang\.org/x/(sys|text)$' --dry-run
```

With no includes, every changed module qualifies. Otherwise, matching any include qualifies. Exclusions take precedence, and `--module` always limits the scan to that exact module. The dry run lists matched module paths in scan order. If nothing matches, the scan succeeds without calling the provider and reports how many modules changed before filtering. JSON exposes that count as `changedModules` and the selected paths as `matchedModules`.

Text is the default output. JSON includes reviewed and changed file counts, exclusions, and findings with the module, path, old or new side, inclusive line range, comment, and model. The comment includes supporting evidence and any suggested next steps. A finding can also include `redFlag`. Separate `evidence` and `check` fields are still accepted for compatibility. An omitted `redFlag` means false. The report includes the total in `redFlags`. The report goes to stdout. Scan does not edit your notebook or create an Agents history entry.

A **Red flag** means the AI found direct evidence of malicious behavior or a clear path to severe harm for a dependency consumer. Verify the evidence and whether the change affects your project. Ordinary findings carry no severity label and never trigger the CI gate. In the web UI, the Modules table and module page link to open red flags for the current comparison. Resolve a finding to clear its indicator. Reopening restores it. Yellow follow-up flags remain personal reminders.

Exit status is **0** for a completed scan (including exclusions), **1** for an operational error, **2** for invalid arguments, and **3** when a completed scan reports a red flag and `--fail-on-red-flags` is set. If a batch fails, the report includes an error and results from completed batches. CI can retain that report as an artifact even when the command exits nonzero.

### Terminal controls

| Keys | Action |
| --- | --- |
| ↑ / ↓ or `k` / `j` | Move through the list |
| Enter / → or `l` | Open the selected module, file, or note |
| ← or `h` | Go back |
| `A` in the module list | Switch between changed files and all dependency files |
| `f`, `[`, `]` | Toggle diff and full source, or move to the previous or next file |
| `<` / `>` | Pan left or right on long lines |
| `v`, then `j` / `k` | Select a range in the full file or within one diff hunk |
| `J` / Alt+↓, `K` / Alt+↑ | Start or extend a selection downward or upward |
| `a`, `e`, `x`, `d` | Add, edit, resolve or reopen, or delete a note |
| `c` | Copy the selected lines and their notes |
| `n`, Shift+↑ / Shift+↓ | Open the notes list, or jump to the previous or next note |
| Tab, `s`, `H` in the notes list | Switch file scope, cycle resolution status, or toggle human-only notes |
| `o` in Diff | List notes outside the displayed hunks. Press Enter to open one in Full file |
| `o` in the all-files notes list | Inspect notes from earlier reviews |
| `r`, Esc | Start an AI review for the selected file, or cancel an active review while browsing |
| `q` | Quit while browsing |

### Review notes

On **Findings**, under **Review notes**, choose **All files** or **This file** (the last file you opened). The **All modules** dropdown narrows either view to one dependency. Select **All modules** again or use **×** to clear that filter. The heading shows how many notes match your filters and the total for the review, for example **37 open of 57 notes**. Findings are grouped by file and ordered by line. Filter by **Reviewer** to see human or AI contributions. Follow-up flags count as human, and edited AI notes keep their original attribution. The **Reported by** dropdown defaults to **All**, which includes human and AI findings. Reviews are listed newest first. Choose one to see its findings. Selecting **Human** clears a specific run, and choosing a run while viewing human findings switches **Reviewer** to **AI**.

Each file header shows the module version when available and the number of notes and flags matching your filters. Each note appears above its full selected range. Flags sit beside their line numbers in the left gutter. Removed and added lines appear in patch order, marked with `−` and `+`. Overlapping notes and flags share their code rows. Full-file selections appear in line order alongside diff selections. Select a line number to open that exact side and line. Select the range in a note’s header to open the note in its file. Both tabs show **Resolve** (or **Reopen**), **Edit**, and a **⋯** menu with **Delete note…**. AI comments explain the risk using the cited code and may suggest a check or mitigation for your project. The run link in the note header opens the originating review.

Both interfaces store notes under `.vendorseal/notes/` in the reviewed module or workspace. In **Diff**, a single note can cover a replacement such as `old 38-39 → new 44-45`. Select from the first removed line to the last added line in the same hunk, or select them in reverse. In **Full file**, you can annotate any text line, including in an unchanged dependency.

In the browser, drag between line numbers or click one number and then the other. In the terminal, press `a` on a line, or press `v`, move to the other end of the range, and press `a` to comment.

Full-file notes match the path, the displayed side, and the SHA-256 hash of the file contents. A note on working-tree source stays current when only the comparison base changes. Notes created in **Diff**, including AI findings, match the path and the SHA-256 hash of the diff. Editing another hunk can move those notes into history.

When a current note starts outside a displayed hunk, **Notes outside this diff** lets you jump to it in **Full file**. In `-print` output, these notes appear after the patch with their original line ranges.

Open **Findings** in the web UI, or press `n` then `o` in the terminal, to inspect notes from earlier reviews. Historical notes are read-only and show the original side and line range. Restoring the matching file contents or diff brings them back inline. With `-module`, the list includes paths belonging to that module in this comparison. Open the full review to see notes for paths missing from both revisions.

### Optional tools

The web UI runs `capslock` on demand to compare capabilities between the base and the working tree. It can also run `govulncheck` to scan project packages. Install optional tools on an absolute `PATH` entry outside the reviewed Git repository.

On **Findings**, **Known vulnerabilities via govulncheck** shows how many vulnerabilities the scan found. A completed scan with zero findings collapses automatically. A scan with findings, incomplete coverage, or an error opens so you can inspect it. Select the heading to expand or collapse it yourself.

Diff shows call sites for capabilities the package gained. Full file shows all reported call sites. Select an underlined call or its right-aligned label to inspect the call path. The ↗ links open symbol documentation. When a Go line directive makes a source location ambiguous, the package finding stays visible with a coverage warning.

On reopening a review, vendorseal can reuse both Capslock scans. It checks the staged sources, Go build settings, and tool binaries for each snapshot independently. An edit to the working tree can trigger a fresh working scan while the baseline stays cached. Vendorseal reuses working evidence when Go selects the same package roots and Capslock previously analyzed them together. It calculates gains against the base selected for this review.

Adding or editing review notes normally reuses the cached scan. Vendorseal includes the notebook in the scan inputs when a package may embed its contents or read them through a link or an assembly include. A nested module is staged on its own unless its workspace, source links, or dependency generation require sibling directories.

The OS user cache under `vendorseal/capslock/` holds up to 32 baseline summaries and 8 compressed working reports. Working reports contain capability names, call sites, documentation links, and call chains. Each working report is limited to 4 MiB compressed and 32 MiB decoded. Larger reports are available for the current session. Removing that directory clears both caches.

On a cache miss, a documentation, license, or test-only edit can still take just one Capslock run. Vendorseal checks the staged inputs and package roots before reusing the working result. Embedded documents count as build inputs. If a dependency uses native code that could read a changed file, vendorseal runs the baseline scan.

AI review supports the `codex`, `claude`, `agy`, and `agent` CLIs. Starting a review sends the selected diffs to the provider. For selected modules with no changed files, Vendorseal sends full text files and anchors findings to their source lines. Vendorseal restricts tools through each CLI's options. Signed-in Claude uses the user's home directory for credentials, and the CLI runs with the user's OS permissions.

**Modules** starts with the changed dependencies selected. Use the header checkbox to select or clear the visible rows. Filtering and switching to **All modules** preserve the other selections. Vendorseal skips a module when local Agents history records a completed review of the same file comparisons, even if it produced zero findings. The provider and model can differ. A partially reviewed module, a module with excluded files, or a module whose review inputs have changed goes back into the queue in full. The button and cost estimate count only queued work. Select **Include previously analyzed modules** for a fresh pass. Choose a provider and model, then **Review N changes**. When unchanged modules are selected, the button counts files. Counts come from the sidebar inventory. **Review module changes** on a module opens this table with that module selected. The model picker remembers your choice for each provider and uses its first listed model when there is no saved match. A review started during model discovery uses the provider’s default.

**Agents** opens the run you just started. Expand **Activity stream** to follow provider requests and batch progress. Consecutive findings share one timestamp, and each file and line range links to its finding. **Module progress** opens expanded so you can see each module’s status and cancel individual modules. **Cancel run** stops the whole operation. Excluded files and their reasons appear in the run details. Reviews continue while the server is running, including when you close the browser tab. Run history is stored per project under the user’s Vendorseal configuration directory. Expand **AI conversation** to see review requests and provider replies as each batch runs. Antigravity can also show reply text as it arrives and retain a partial reply if the request stops. The transcript stores review instructions, the submitted diff or source text, and structured findings replies alongside the run history. Each message can be expanded individually. Older runs can have activity without a recorded conversation.

**Open Findings** opens the top of the project’s Findings page. Use the **Reported by** filter to narrow the list. A finding link in the Activity stream jumps directly to that finding and offers **Show only this run**. Each new agent note links back to its originating run, including after a later review recognizes the same finding.

When Capslock results are available, the AI review includes a newly gained capability’s name only if one of its call sites appears on an added or modified line. The module and file views show the full capability reports.

Canceling keeps findings already saved. On a module page, **Known vulnerabilities via govulncheck** shows that module’s results from the shared project scan. **Compare on Open Source Insights** opens a comparison when both module versions are published.

| CLI | Authentication |
| --- | --- |
| `codex` | `OPENAI_API_KEY`, `CODEX_API_KEY`, or a file-backed CLI login |
| `claude` | `ANTHROPIC_API_KEY`, `CLAUDE_CODE_OAUTH_TOKEN`, or native CLI sign-in |
| `agy` | `GEMINI_API_KEY` or CLI sign-in |
| `agent` | `CURSOR_API_KEY` or persistent CLI sign-in |

On Windows, Vendorseal recognizes native executables and npm `.cmd` launchers for `.exe` files and plain Node scripts. It starts the target directly so multiline instructions reach the provider as a single argument.

### Reviewing an untrusted checkout

Vendorseal checks tool and sign-in paths against the enclosing Git worktree, including sibling directories of a nested module. Manifest parsing runs offline with the local Go toolchain. Vendoring may download dependencies according to the user's Go settings.

Git comparisons use local objects. If a partial clone is missing a tree or blob, make it available locally before opening the review. The notebook requires ordinary directories at `.vendorseal/` and `.vendorseal/notes/` and reads regular JSON files up to 64 MiB each.

The web server listens on `127.0.0.1` and checks the HTTP host and the browser origin for changes. The initial link carries a random ticket in its fragment. The browser removes the fragment, exchanges the ticket for an API credential, and stores it in local storage for that origin. The credential expires when the server stops. Ordinary project links contain no credentials. When the browser opens automatically, the launch link appears in the browser launcher's arguments. Use `-no-browser` to open it manually on a shared machine.

Source and note views display bidirectional controls and other invisible characters as visible markers. AI findings are checked against the reviewed diff before they are stored.

## Development

The application uses the Go standard library. Run the Go and browser-interface checks with these commands.

```sh
go vet ./...
go test -race ./...
node --test internal/webui/static/*.test.mjs
```

Run `go test -count=1 -v ./internal/ai` on Linux or Windows to check provider setup on that OS. Linux tests exercise credential-file discovery and desktop session bus selection. Windows tests launch a fixture through a standard npm wrapper and check the arguments and input received by the child. With Node and npm installed, they also exercise a wrapper generated by npm with the actual Node executable.

On macOS, the installed-CLI tests use temporary profiles and synthetic input. This command checks both Codex authentication modes, Antigravity’s review stream, and Cursor’s workspace selection. The tests restrict CLI connections to their loopback fixtures.

```sh
VENDORSEAL_TEST_CODEX=1 VENDORSEAL_TEST_AGY=1 VENDORSEAL_TEST_CURSOR=1 \
  go test -count=1 -run 'TestInstalled(Codex|Agy|Cursor)' ./internal/ai
```
