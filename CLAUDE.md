# Working on Readroom

Readroom is the owner's personal self-hosted RSS/Atom reader: one Go binary, one SQLite file.
**Read `docs/SPEC.md` first** — it holds what the app does, every design decision with its reason, the
known limitations and the backlog. `README.md` is the quick start and API reference. Keep both current
when behaviour changes; add new decisions to the table in SPEC §8. `docs/SELF-HOSTING.md` is the
step-by-step guide for someone running their own instance, with screenshots in `docs/img` (of
invented feeds, never the owner's): keep it current too when installation, settings or what its
pictures show changes.

## How to work here

- **Go may not be installed on the host.** Every `make` target runs the toolchain in Docker
  (`golang:1.27-alpine`, caches in `~/.cache/readroom-go`). Use `make build`, `make test`, `make vet`.
- **Preview locally, don't deploy.** During the testing phase the owner wants to see changes on a
  locally running server, and wants commits, pushes and deployments only when asked.
  `make run` serves on `127.0.0.1:8090` with `./readroom.db` (git-ignored) and no token.
  Port 8080 is taken on the owner's machine.
- **Everything must be embedded.** No fonts, scripts or styles from other hosts — the app has to work
  on a local network with no internet. A CSP header and a test enforce this; don't weaken either.
- **The UI is a client of the REST API.** New behaviour goes into the API first; the web script calls
  it. No frontend framework, no build step.
- **`app.js` runs once per page, not once per load.** While the player is on, `player.js` swaps page
  content in place and calls `readroomBoot` again. So in `app.js`: register listeners with `on(target,
  type, fn)` (they end with the page), never `addEventListener` directly; and move with
  `readroomNav.go/replace/reload`, never `location.href = …` or `location.reload()`. After touching
  navigation or page start-up, test with a recording playing as well as without.
- **Check the UI in a browser** at phone and desktop widths, in light and dark, before calling a
  visual change done. The owner reads mostly on a phone and found high-contrast colours tiring.
- Schema changes are forward-only migrations appended to `migrations` in `internal/store/store.go`.
  Derived columns are recomputed by `backfillText` when a migration resets `text_length` to -1.
- The owner writes in Polish; code, comments, commit messages and these documents are in English.

## Deployment (when asked)

The repository is public: it must not say where or how the owner's own instance runs — no host,
hardware, address, deployed version or model names. That lives in the owner's private notes outside
this repository; update it there after a deployment, and keep such details out of code comments,
documents and commit messages here.

`main` is protected: changes go in by pull request, and `.github/workflows/ci.yml` runs `go vet` and `go test` on each one.

What the repository does say is how anyone gets a build: a push to `main` (when asked), unless only
documentation changed, makes `.github/workflows/image.yml` run the tests and publish
`ghcr.io/defkode/readroom:latest` plus `:sha-<commit>`, and then the bare binaries for worker
machines as the release tagged `rolling` (the README's download address points at it). Wait for the
run to go green (`gh run watch`) before deploying, then check `/healthz` on the instance.
`deploy/tailscale-compose.yaml` is an example of running it behind a Tailscale node.

Gotchas learned the hard way:

- A Tailscale container waits only **60 seconds** for its login link to be approved, then restarts
  with a new link. Take the newest link from the container log and approve it immediately; a late
  click leaves a dead machine in the tailnet that must be removed.
- The service inside the compose network is named `app`, not `readroom`: the Tailscale container's
  own hostname is `readroom` and would shadow it.
- A token must never be committed or echoed.

## Summaries

The server never calls a model. `readroom summarize` (or any agent) reads
`GET /api/v1/summaries/pending` and writes back with `PUT /api/v1/entries/{id}/summary`. New feeds have it on; each can turn it off
with their "AI summary" setting. See SPEC §4.

## The worker

`readroom worker` runs the client jobs — summaries (above), AI clean-up, translation and listening (below) — on the owner's desktop:
one systemd user service (`readroom-worker.service`, written by `readroom worker install`), set up in
`~/.config/readroom/worker.toml`. After changing anything in `cmd/readroom`, run `make install`,
which puts this checkout's binary in `~/.local/bin` and restarts the worker. `readroom worker check` tries every part; `journalctl --user -u readroom-worker`
shows what it did. See SPEC §4.

## AI clean-up

Per feed, off by default (`ai_cleanup`). For a feed that has it on, a model reads every article before
it is shown: it says the language and gives each block a role (keep, drop, heading, text, quote, ref). The
model never writes article text — `internal/htmlx/clean.go` cuts the blocks (`Blocks`) and builds the
clean copy from the roles (`Assemble`), stored as Markdown beside the untouched original. `Entry.Body()`
returns the clean copy when there is one, so everything downstream uses it; `Entry.Source()` is the
article as it came. New articles of such a feed are *held* (`entries.held`: in no list or count) until
`PUT /api/v1/entries/{id}/cleanup` or a reported failure releases them — any new list or count query
must exclude held entries. A clean copy ends with a "Links" list (the text's links and the author's
`ref` blocks) that speech, translation and summaries never get — `htmlx.linksSection` finds it. The
saved-articles feed has clean-up on by default. `readroom clean` / the worker's `[cleanup]` section is the client. See SPEC §4.

## Translation

Optional: `READROOM_LANGUAGE=pl` on the server turns it on; without it nothing about translation shows.
Same shape again — the Translate button in an article queues it, `readroom translate` (or the worker's
`[translations]` section, or any client) reads `GET /api/v1/translations/pending` and writes back with
`PUT /api/v1/entries/{id}/translation`. The article travels as *pieces* (runs of inline HTML) that the
server cuts and reassembles in `internal/htmlx` — `Pieces` and `ReplacePieces` must stay in step, since
a translation is matched to its text only by their count and order. See SPEC §4.

## Listening

Same shape as summaries: the server never runs a speech model. The headphones button in an article
queues it; `readroom speak` (or any client) reads `GET /api/v1/audio/pending` and uploads a recording
with `PUT /api/v1/entries/{id}/audio`. Keep that API ignorant of what makes the audio — the owner
wants to be able to swap the text-to-speech engine. `readroom speak -cmd` runs any command from text
on stdin to audio on stdout; `deploy/tts/tiny-voca-speak` (a uv script) is the one in use for English.
An article with a translation is read in it; the queue names the text's language and the worker's
`[speech.for.<code>]` sections pick a command for it. Such a command is the owner's own script, kept
outside this repository, and Readroom must know nothing about what is behind it — no engine, service
or language runtime named here. The owner's Polish voice is a paid service: do not make it speak
without their say. Recordings
are deleted after 30 days. See SPEC §4.
