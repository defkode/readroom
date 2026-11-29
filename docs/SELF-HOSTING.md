# Running your own Readroom

Readroom is a small feed reader you host yourself: one program, one database file, and a web app for
your phone and your desktop. This guide takes you from nothing to a reader you use every day:
installed, reachable from your phone, on its Home Screen as an app, backed up and kept up to date.

It assumes you are at home in a terminal and have used Docker Compose before. What Readroom does
and why is in the [README](../README.md) and the [specification](SPEC.md); this is only about
running it.

To look before you deploy anything: [Try it first, on your own computer](#try-it-first-on-your-own-computer).
Then, for an installation that is always there:

1. [Install](#1-install)
2. [Sign in](#2-sign-in)
3. [Add your feeds](#3-add-your-feeds)
4. [Give it an HTTPS address](#4-give-it-an-https-address)
5. [Install it as an app (PWA)](#5-install-it-as-an-app-pwa)
6. [Back it up](#6-back-it-up)
7. [Update](#7-update)
8. [AI features (optional)](#8-ai-features-optional)

And for reference: [Without Docker](#without-docker) · [Settings](#settings) ·
[When something is wrong](#when-something-is-wrong)

## Try it first, on your own computer

You do not have to deploy anything to see Readroom. It is a single program: download it, start it,
open a browser. On Linux or a Mac:

```sh
mkdir readroom-try && cd readroom-try
os=$(uname -s | tr A-Z a-z); arch=$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')
curl -fL -o readroom "https://github.com/defkode/readroom/releases/latest/download/readroom-$os-$arch"
chmod +x readroom
READROOM_ADDR=127.0.0.1:8090 ./readroom
```

Now open <http://localhost:8090>. There is no sign-in: started like this Readroom has no token and
lets in anybody who can reach it, which is why `READROOM_ADDR` keeps it to this computer alone.
Subscribe to a feed or two ([step 3](#3-add-your-feeds)) and look around. Ctrl+C stops it.

- **Everything it keeps is `readroom.db`, in that directory.** Start it there again and it is all
  still there; delete the directory and nothing of it is left on your computer.
- **What you collect is not lost when you move on.** That file is the same database a server uses,
  so it can go onto one later, as a restore ([step 6](#6-back-it-up)).
- **For reading on this one computer, this can be all there is.** Chrome and Edge will even install
  it as an app from `localhost` ([step 5](#5-install-it-as-an-app-pwa)). What a server adds is your
  phone, and feeds that keep being fetched while this computer is off.

There is no Windows build; there, run these commands in WSL.

## What you need

For the installation that is always there:

- **A computer that stays on.** Anything that runs Docker on a 64-bit Intel, AMD or ARM processor:
  a Raspberry Pi, a NAS, a mini PC, a rented server. Readroom is light — the image is about 35 MB
  and the server uses around 16 MB of memory when idle.
- **Docker with the Compose plugin** (`docker compose version` answers). If you would rather not use
  Docker, see [Without Docker](#without-docker).
- **Port 8090 free**, or any other you choose.

That is all: no database server, no account anywhere. The AI features — summaries, clean-up,
translation, articles read aloud — are optional and run on a second computer of yours; they are
[step 8](#8-ai-features-optional) and can wait.

## 1. Install

Make a directory for it and, inside, a file named `compose.yaml`:

```sh
mkdir ~/readroom && cd ~/readroom
```

```yaml
services:
  app:
    image: ghcr.io/defkode/readroom:latest
    restart: unless-stopped
    ports:
      - "8090:8090"
    environment:
      READROOM_TOKEN: ${READROOM_TOKEN:?set READROOM_TOKEN in the .env file next to this one}
      TZ: Europe/Berlin          # your time zone: dates and "Today" follow it
    volumes:
      - readroom-data:/data

volumes:
  readroom-data:
    name: readroom-data
```

Readroom has no user accounts. One **access token** opens both the web app and the API, so make a
long random one, in a file named `.env` beside `compose.yaml`:

```sh
echo "READROOM_TOKEN=$(openssl rand -hex 24)" > .env
chmod 600 .env
```

Start it and check that it answers:

```sh
docker compose up -d
curl http://localhost:8090/healthz        # ok
```

If it does not say `ok`, `docker compose logs app` says why; a healthy start ends with
`msg="readroom listening" addr=:8090`.

Everything Readroom keeps — feeds, articles, saved images, what you have read — is one SQLite file
in the `readroom-data` volume. The token is not in it.

## 2. Sign in

Open `http://<your server's address>:8090` in a browser. It asks for the access token: the value
after `=` in `.env` (`cat .env` shows it).

<img src="img/sign-in.png" alt="The sign-in page: a field for the access token and a Sign in button" width="270">

A browser that has signed in stays signed in for about 400 days. Every device signs in once, with
the same token.

## 3. Add your feeds

Home is empty at first. Go to **Manage feeds** — the Manage tab on a phone; on a wider screen, the
gear beside the name and then Manage feeds.

<img src="img/manage-feeds-phone.png" alt="Manage feeds: a form to subscribe, the list of feeds by category, and the Collection section" width="270">

- **One feed:** type its address, or just the site's — Readroom finds the feed from a page — and
  press Subscribe. A category is optional but worth giving: Home is a list of your categories. The
  menu beside the button says how much of what the feed already holds should start as unread.
- **Many at once:** export an OPML file from the reader you use now and give it to
  **Import OPML**, under Collection.
- **A single article,** without subscribing to anything: paste its address into the second field.

Tapping a feed in the list opens its settings: its name and category, how long to keep its articles,
and whether to keep full local copies of them.

From there it is a reader: categories on Home, a list of what is unread in each, and the article.

<p>
<img src="img/list-phone.png" alt="A category's unread articles on a phone, some with an AI summary" width="270">
<img src="img/article-phone.png" alt="An article on a phone, with its AI summary above the text" width="270">
</p>

<img src="img/list-desktop.png" alt="The same list on a desktop, with the feeds in a sidebar" width="820">

(The summaries marked AI in these pictures come from [step 8](#8-ai-features-optional). Without it
a list shows the opening of each article instead.)

## 4. Give it an HTTPS address

What you have now works for every device on your local network, in a browser tab, over plain
`http://`. There are two reasons to go further: to read when you are away from home, and because
phones and desktop browsers only install a web app ([step 5](#5-install-it-as-an-app-pwa)) from an
address that starts with `https://`.

One thing to know before choosing how. Readroom is built for one person: it has a single token, no
accounts, and it does not slow down or lock out someone who keeps guessing at the sign-in page. A
random 48-character token cannot be guessed, but a personal reader is still better off on a private
network than on the open internet. Option A gives you that.

Whichever you choose, Readroom has to be at the top of its own host name
(`https://readroom.example.com/`), not under a path of another site (`https://example.com/readroom/`).

### Option A: Tailscale

[Tailscale](https://tailscale.com) joins your devices into a private network of their own (a
*tailnet*) and can give a machine in it a real HTTPS certificate. Readroom then answers at
`https://readroom.<your-tailnet>.ts.net`, only to your own devices, with no port opened on your
router.

1. In the Tailscale admin console, on the DNS page, switch on **MagicDNS** and **HTTPS
   certificates**. Install Tailscale on your phone and sign in.
2. Replace `compose.yaml` with the file below. It is the same `app` as before, plus a Tailscale node
   of its own in front of it.
3. `docker compose up -d`, then at once `docker compose logs tailscale`: the log holds a login link.
   Open the newest one and approve the machine **within 60 seconds** — after that the container
   starts again with a new link, and a link approved late leaves a dead machine in your tailnet that
   you have to remove in the admin console. (To skip the race, create an auth key in the admin
   console and add `- TS_AUTHKEY=tskey-auth-…` to the `tailscale` service's `environment`.)
4. Open `https://readroom.<your-tailnet>.ts.net`. The first visit can take a few seconds while the
   certificate is made.

```yaml
services:
  tailscale:
    image: tailscale/tailscale:latest
    hostname: readroom           # the machine's name in your tailnet
    environment:
      - TS_STATE_DIR=/var/lib/tailscale
      - TS_USERSPACE=true
      - TS_SERVE_CONFIG=/config/serve.json
      - TS_ENABLE_HEALTH_CHECK=true
      - TS_LOCAL_ADDR_PORT=127.0.0.1:9002
    volumes:
      - tailscale-state:/var/lib/tailscale
    command:
      - sh
      - -c
      - |
        mkdir -p /config
        cat > /config/serve.json <<'EOF'
        {"TCP":{"443":{"HTTPS":true}},"Web":{"$${TS_CERT_DOMAIN}:443":{"Handlers":{"/":{"Proxy":"http://app:8090"}}}}}
        EOF
        exec /usr/local/bin/containerboot
    healthcheck:
      test: ["CMD", "wget", "-q", "-O", "/dev/null", "http://127.0.0.1:9002/healthz"]
      interval: 15s
      timeout: 5s
      retries: 10
      start_period: 60s
    restart: unless-stopped
  # Keep this service named "app": the Tailscale container is itself called
  # "readroom", and a service of that name would be hidden behind it.
  app:
    image: ghcr.io/defkode/readroom:latest
    restart: unless-stopped
    environment:
      READROOM_TOKEN: ${READROOM_TOKEN:?set READROOM_TOKEN in the .env file next to this one}
      TZ: Europe/Berlin
    volumes:
      - readroom-data:/data

volumes:
  readroom-data:
    name: readroom-data
  tailscale-state:
```

The `ports` lines are gone, so nothing is published on the host any more. Put them back if you also
want `http://<server>:8090` on the local network — it keeps the reader reachable at home when the
internet is down.

### Option B: your own reverse proxy

If you already run a web server with certificates, put Readroom behind it. With
[Caddy](https://caddyserver.com), which gets the certificate by itself, the whole configuration is:

```
readroom.example.com {
    reverse_proxy 127.0.0.1:8090
}
```

and in `compose.yaml` the port becomes `"127.0.0.1:8090:8090"`, so that only the proxy reaches it.

For any other proxy, three things matter:

- pass the `Host` header on and send `X-Forwarded-Proto: https`, which makes Readroom mark its
  sign-in cookie as HTTPS-only;
- allow request bodies of 64 MB if you will have articles read aloud — recordings are uploaded
  through the proxy, and nginx for one stops at 1 MB unless told `client_max_body_size 64m;`;
- serve it at the root of the host name, as said above.

## 5. Install it as an app (PWA)

Readroom is an installable web app. Installed, it has its own icon and opens in its own window,
without the browser's address bar and tabs — on a phone it looks and behaves like any other app.

<img src="img/home-phone.png" alt="Readroom installed on a phone: Home with its categories, and the app's own tab bar" width="270">

Open Readroom at its `https://` address, sign in, and then:

| Where | How |
|---|---|
| **Android**, Chrome | ⋮ menu → **Add to Home screen** → **Install** (some versions say **Install app** in the menu) |
| **Android**, Firefox | ⋮ menu → **Add app to Home screen** |
| **iPhone, iPad**, Safari | Share button → **Add to Home Screen** → **Add** |
| **Computer**, Chrome or Edge | the install icon at the right end of the address bar; or the menu → **Cast, save and share** → **Install page as app…** in Chrome, **Apps** → **Install this site as an app** in Edge |
| **Mac**, Safari | **File** → **Add to Dock** |

Browsers rename these items now and then; look for "Install" or "Add to Home Screen".

Things to know:

- **It needs HTTPS.** Android and desktop browsers offer to install only from an `https://` address
  (or from `localhost`). From plain `http://`, Android adds a shortcut that opens an ordinary
  browser tab — if that is what you got, remove it, do [step 4](#4-give-it-an-https-address) and
  install again. An iPhone adds it to the Home Screen either way.
- **It may ask for the token once more.** On some systems the installed app keeps its own sign-in,
  apart from the browser's.
- **On Android it joins the Share menu.** Share a page from the browser to Readroom and the article
  is saved under Saved articles. (Android only.)
- **It still needs the server.** The app is the server's pages in a window of their own: there is no
  offline copy on the phone. Away from home that means the phone has to reach the server — with
  option A, Tailscale has to be on.
- **There is nothing to update on the phone.** A new version on the server is simply there the next
  time the app is opened.
- **It belongs to the address it was installed from.** If the address changes, remove the app and
  install it again from the new one.

## 6. Back it up

The whole collection is one file, and Readroom hands out a consistent copy of it while running:

- in the app: **Manage feeds → Collection → Download everything**;
- from a script: `GET /api/v1/export/db`.

Do not copy the file out of the volume while the server runs instead; such a copy can be caught
mid-write.

A daily backup that keeps two weeks, as a script to run from cron:

```sh
#!/bin/sh
set -eu
DIR="$HOME/readroom"                      # where compose.yaml and .env are
URL=http://127.0.0.1:8090
. "$DIR/.env"
mkdir -p "$DIR/backups"
curl -fsS -H "Authorization: Bearer $READROOM_TOKEN" \
  -o "$DIR/backups/readroom-$(date +%F).db" "$URL/api/v1/export/db"
find "$DIR/backups" -name 'readroom-*.db' -mtime +14 -delete
```

Then copy `backups/` somewhere that is not this machine. **Export OPML**, in the same place in the
app, is a much smaller thing: the list of feeds with their settings, and no articles.

**To restore** — on this machine or a new one — stop the server, put the file in the volume as
`readroom.db`, and start it again:

```sh
cd ~/readroom
docker compose stop
docker run --rm -v readroom-data:/data -v "$PWD/backups":/backup:ro busybox sh -c \
  'rm -f /data/readroom.db-wal /data/readroom.db-shm &&
   cp /backup/readroom-2026-11-29.db /data/readroom.db &&
   chown 65532:65532 /data/readroom.db'
docker compose start
```

The helper container is there because Readroom's own image holds nothing but the program — no
shell, no `cp` — and `65532` is the user it runs as.

## 7. Update

Nothing updates by itself. When you want the newest version:

```sh
cd ~/readroom
docker compose pull && docker compose up -d
docker compose exec app /readroom version     # the commit it was built from
```

- **Back up first** ([step 6](#6-back-it-up)). An update may change the database's layout, and
  that only goes forward: once a newer version has opened the file, an older one may not be able
  to. Going back then means the older image *and* the backup from before.
- `:latest` is always the newest build of the `main` branch; there are no numbered releases. Every
  build is also published as `:sha-<commit>`, so to stay on one, or go back to it, put that tag in
  `compose.yaml` — the available ones are listed on the
  [package page](https://github.com/defkode/readroom/pkgs/container/readroom), and what changed is
  in the [commit history](https://github.com/defkode/readroom/commits/main).

## 8. AI features (optional)

Readroom can show an AI summary of every article, have a model strip an article of everything that
is not the article, translate one into your language, and read one aloud. The server does none of
that itself — which is why it fits on something small. It only keeps queues of work, and a second
program, the **worker**, empties them using models you run yourself or pay for.

The worker is the same `readroom` program, started as `readroom worker` on a computer that has the
models — usually a desktop. It needs to reach the server's address and uses the same token. The
work is done while that computer is on, and waits when it is not.

In short:

```sh
readroom worker init       # writes ~/.config/readroom/worker.toml to fill in
readroom worker check      # tries the server, the token, each model and the voice
readroom worker install    # keeps it running in the background (systemd)
```

The README has all of it: [downloading the program and setting the worker
up](../README.md#the-worker-clean-up-summaries-listening-and-translation), and what each feature
does — [summaries](../README.md#summaries), [AI clean-up](../README.md#ai-clean-up),
[translation](../README.md#translation) and [listening](../README.md#listening).

Two things concern the server:

- **Translation is switched on at the server**, by naming your language in `compose.yaml`
  (`READROOM_LANGUAGE: pl`, under `environment`) and running `docker compose up -d`.
- **AI clean-up holds articles back.** A feed with clean-up switched on shows a new article only
  after the worker has been through it. If that computer is off, those articles wait.

## Without Docker

The program from [Try it first](#try-it-first-on-your-own-computer) is all a server needs too: one
file, with nothing to install beside it. This time it gets a token and runs as a service. On a Linux
server with systemd:

```sh
arch=$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')
sudo curl -fL -o /usr/local/bin/readroom \
  "https://github.com/defkode/readroom/releases/latest/download/readroom-linux-$arch"
sudo chmod +x /usr/local/bin/readroom
readroom version
```

Save this as `/etc/systemd/system/readroom.service`:

```ini
[Unit]
Description=Readroom
After=network-online.target
Wants=network-online.target

[Service]
DynamicUser=yes
StateDirectory=readroom
Environment=READROOM_DB=/var/lib/readroom/readroom.db
Environment=READROOM_TOKEN_FILE=/var/lib/readroom/token
ExecStart=/usr/local/bin/readroom
Restart=on-failure

[Install]
WantedBy=multi-user.target
```

and start it:

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now readroom
curl http://localhost:8090/healthz        # ok
sudo cat /var/lib/readroom/token          # the access token, made on first start
```

Here the token is made by Readroom itself, on first start, and kept beside the database. Further
[settings](#settings) go in as more `Environment=` lines. To update, download the file again and
`sudo systemctl restart readroom`; `journalctl -u readroom` is the log. Backups work as in
[step 6](#6-back-it-up); to restore, stop the service and put the file at
`/var/lib/readroom/readroom.db`.

To build it yourself, clone the repository and run `make build` (it needs Docker, not Go), which
leaves the program at `bin/readroom`; or, with a `.env` as in [step 1](#1-install),
`docker compose up -d --build` there to build and run the image from source.

## Settings

All of them are environment variables of the server.

| Variable | Default | |
|---|---|---|
| `READROOM_TOKEN` | *(none)* | the access token. Without one, anybody who can reach the port is in |
| `READROOM_TOKEN_FILE` | | read the token from this file instead; if the file is not there, a random token is written to it on first start |
| `READROOM_ADDR` | `:8090` | address to listen on |
| `READROOM_DB` | `/data/readroom.db` in the image, else `./readroom.db` | where the database is |
| `READROOM_INTERVAL` | `30m` | how often each feed is fetched; at least `1m` |
| `READROOM_LANGUAGE` | *(none)* | your language as a code such as `pl` or `de`: lets an article be translated into it. Without it nothing about translation appears |
| `READROOM_SUMMARY_MIN_CHARS` | `1500` | articles shorter than this are not queued for an AI summary |
| `READROOM_LOG` | `info` | `debug` logs every request |
| `TZ` | UTC in the image | your time zone, such as `Europe/Berlin`: the dates shown, and what counts as "today" |

`GET /healthz` answers `ok` without a token, for whatever watches your services.

## When something is wrong

| What you see | Why, and what to do |
|---|---|
| `docker compose up` stops with *set READROOM_TOKEN in the .env file…* | There is no `.env` beside `compose.yaml`, or it has no `READROOM_TOKEN=` line. Make it as in [step 1](#1-install). |
| "That token isn't right." | The token is the part of `.env` after `=`, with no spaces or quotes. If you changed `.env`, run `docker compose up -d` again so the server takes the new one. |
| You have lost the token | It is in `.env`. With `READROOM_TOKEN_FILE` in Docker: `docker compose cp app:/data/token - \| tar -xO`. |
| The container stops at once; the log says `unable to open database file` | `/data` is a directory of the host that Readroom's user (`65532`) may not write to. Use the named volume as in step 1, or add `user: "1000:1000"` to the service, with the numbers of the directory's owner (`id -u`, `id -g`). |
| `port is already allocated` | Something else has 8090. Change the first number in `ports`, for example `"9000:8090"`. |
| The browser offers no "Install" | The address is not `https://`: see [step 4](#4-give-it-an-https-address). |
| Times are off by a few hours | Set `TZ` (see [Settings](#settings)). |
| A feed's name is red, or Home says a feed needs attention | Three fetches in a row failed. Manage feeds shows the reason and a Retry button; a feed that has moved needs its new address in its settings. |
| New articles of one feed never arrive | If that feed has AI clean-up on, they are waiting for the worker ([step 8](#8-ai-features-optional)). Start the worker, or switch clean-up off in the feed's settings and they appear as they came. |
| No summaries, translations or recordings appear | The worker is not running, or cannot reach something. On its computer: `readroom worker check`, and `journalctl --user -u readroom-worker` for what it has been doing. |
| The Tailscale container keeps restarting with a new login link | The link was not approved within 60 seconds. Approve the newest one straight away, or use an auth key ([option A](#option-a-tailscale)). |

For anything else, `docker compose logs -f app` shows what the server is doing, and
`READROOM_LOG: debug` under `environment` makes it log every request.

To start again from an empty reader without reinstalling: **Manage feeds → Collection → Reset
database**, and type `reset` to confirm. It deletes every feed and article; the token and the settings above stay.
