# Overwatch Site Agent

Unattended per-venue daemon for [Overwatch](https://ow2.lasertag.net.au). It
connects to the local O-Zone server's WebSocket API (TCP `12113`),
batches telemetry, and pushes it to the central Overwatch server over HTTPS with
a per-site token. It buffers in memory when central is unreachable and replays on
reconnect.

It only reads from O-Zone, with one exception: when staff light up a pack from
Overwatch, it selects that pack, and deselects it again when they turn it off,
after five minutes or when the game ends. `ENABLE_COMMANDS=false` stops this,
along with every other command from Overwatch.

One agent runs per venue. It needs outbound HTTPS to the central server and LAN
access to the O-Zone server — no inbound ports, except UDP `12106` for auto
discovery and the report-only listener (see
[Finding O-Zone automatically](#finding-o-zone-automatically)).

## Quick start (Docker)

```bash
cp .env.example .env     # set CENTRAL_API_URL, AGENT_TOKEN, OZONE_WS_HOST
docker compose up -d
docker compose logs -f   # watch it connect + push
```

Or run the prebuilt image directly:

```bash
docker run -d --restart unless-stopped --name overwatch-agent \
  --add-host host.docker.internal:host-gateway \
  -e CENTRAL_API_URL=https://ow2.lasertag.net.au/api/agent/ingest \
  -e AGENT_TOKEN=OW2_xxx \
  -e OZONE_WS_HOST=192.168.1.50 \
  ghcr.io/OWNER/overwatch-agent:latest
```

Or let it find O-Zone by itself. That needs host networking, because the
announcement it listens for is a LAN broadcast that never reaches a bridge
network. Every listener then binds the host directly, so keep the health
endpoint on loopback:

```bash
docker run -d --restart unless-stopped --name overwatch-agent \
  --network host \
  -e CENTRAL_API_URL=https://ow2.lasertag.net.au/api/agent/ingest \
  -e AGENT_TOKEN=OW2_xxx \
  -e OZONE_WS_HOST=auto -e OZONE_SID=4242 -e OZONE_ARENA=1 \
  -e HEALTH_ADDR=127.0.0.1:8088 \
  ghcr.io/OWNER/overwatch-agent:latest
```

With the print-server proxy or the control panel on, bind them to the venue LAN
address too (`PROXY_LISTEN_ADDR=<LAN-IP>:12123`, `ADMIN_API_ADDR=<LAN-IP>:8097`);
ports `12123`, `8088` and `8097` must be free on the host.

## Windows (no Docker)

On Windows the agent runs as a native **Windows service** from one executable —
no Docker. Download `overwatch-agent_<version>_windows_setup.exe` from the
[releases](https://github.com/DorwardTech/Overwatch2-Agent/releases) and run it.
One installer covers x64 and Arm64; it puts the agent in *Program Files*,
registers the service, and offers to open the setup page when it finishes.

That page is a browser form for the venue's settings, with a **Test this
connection** button for Overwatch and for the game server, and a **Save and
start** button. No file editing, and no reading a log to find out whether the
token was right. (It is on the Start Menu as **Overwatch Agent Setup**, and
`overwatch-agent setup` opens the same page from an elevated prompt.)

The per-architecture `.zip` archives are still published for scripted rollouts;
[WINDOWS.md](WINDOWS.md) covers installing from one, and the installer's silent
switches.

[WINDOWS.md](WINDOWS.md) is the full guide: where files live, the firewall,
the print-server proxy, upgrading and troubleshooting. An O-Zone game server
is a separate appliance: the agent runs on another machine on the venue LAN,
never on it.

## Configuration

| Variable | Required | Default | Description |
|---|---|---|---|
| `CENTRAL_API_URL` | ✅ | — | Full ingest endpoint, e.g. `https://ow2.lasertag.net.au/api/agent/ingest` |
| `AGENT_TOKEN` | ✅ | — | This venue's token (`OW2_<id>_<secret>`), issued from the Sites screen |
| `OZONE_WS_HOST` | | `127.0.0.1` | O-Zone server host: its LAN IP, or `auto` to find it from its LAN announcement (see [Finding O-Zone automatically](#finding-o-zone-automatically)). O-Zone is a separate appliance, so never `localhost` or `host.docker.internal` |
| `OZONE_WS_PORT` | | `12113` | O-Zone WebSocket port |
| `OZONE_SID` | | — | Auto mode only: use only the server announcing this site id (1–10 digits, compared as a number). Ignored, with a log line, with a fixed host |
| `OZONE_ARENA` | | — | Auto mode only: use only this arena (0–255), compared exactly as the server announces it. Ignored, with a log line, with a fixed host |
| `OZONE_LIB_PORT` | | `12106` | UDP port the announcement arrives on (advanced) |
| `ENABLE_LIB_LISTENER` | | `true` | With a fixed `OZONE_WS_HOST`: listen for the announcement and report what is heard, without ever changing the host. `false` opens no socket. Auto mode always listens |
| `PRINT_SERVER_ABSENT_AFTER` | | `3` | Failed connections to the print server in a row, spread over at least 10 minutes, after which it is treated as absent: results and cache refresh pause, and it is checked again only between games (see [A game server without a print server](#a-game-server-without-a-print-server)). `0` turns this off |
| `PRINT_SERVER_RECHECK_MAX` | | `900` | Longest wait, in seconds, between checks of a print server treated as absent (kept between `60` and `3600`) |
| `PRINT_SERVER_KEEP_OPEN` | | `true` | Keep one connection to the print server open, between games and through them, instead of connecting for each piece of work (see [The print-server connection](#the-print-server-connection)). `false` connects and disconnects as before 1.11.0 |
| `ENABLE_SCOREBOARD` | | `false` | During games, read the live scoreboard (alias, score, team) for Overwatch and `GET /api/scoreboard`. Needs the game server's API licence and a free External scoreboard slot (see [The live scoreboard](#the-live-scoreboard)) |
| `SCOREBOARD_SLOT` | | `1` | Which External scoreboard slot to use, `1` to `6` as the licence numbers them |
| `OZONE_SCOREBOARD_PORT` | | `12127` | The game server's scoreboard port (advanced) |
| `POLL_INTERVAL` | | `5` | Seconds between fast polls (server state + active packs) |
| `SLOW_POLL_INTERVAL` | | `60` | Seconds between slow polls (teams, games, licences) |
| `BUFFER_MAX` | | `2000` | Max telemetry batches buffered while central is unreachable |
| `HEALTH_ADDR` | | `:8088` | Bind address for the health endpoint |
| `LOG_FILE` | | — | Also write the log to this file, rotated at 10 MB with five kept. Windows default: `<data>\logs\agent.log` |
| `AGENT_DATA_DIR` | | — | Data directory the cache, spill files, log and `agent.env` default to. Windows default: `%ProgramData%\Overwatch Agent` |
| `AGENT_ENV_FILE` | | — | `KEY=VALUE` file applied at startup (or `--config PATH`); the environment takes precedence over it |

The agent exits immediately if `CENTRAL_API_URL` or `AGENT_TOKEN` is missing,
or, in auto mode, if `OZONE_SID` or `OZONE_ARENA` is malformed.
Settings can also come from a `KEY=VALUE` file — the same lines as
`.env.example` — given as `--config PATH`, as `AGENT_ENV_FILE`, or found as
`agent.env` in the data directory; anything already set in the environment wins.

## The live scoreboard

With `ENABLE_SCOREBOARD=true` the agent reads the game server's scoreboard
while a game is on and keeps the latest one: each player's alias, score,
team, bases destroyed and targets hit. It goes to Overwatch with the telemetry and is served on the admin API at
`GET /api/scoreboard`. The last game's scores stay until the next game.

The game server allows one connection for each External scoreboard slot in the
venue's licence, and the venue's own screens use the same slots. Give the agent
a spare one with `SCOREBOARD_SLOT`. The agent takes the slot when it starts and
keeps it, between games too, until it stops. If the connection drops it
reconnects by itself: within a few minutes at most, and straight away when a
game starts. If the slot is refused, everything else carries on and the reason
is in the log, the self-report (`agent.scoreboard`) and `GET /api/scoreboard`.

An alias can be a player's real name. Keep the admin API's token private.

## Finding O-Zone automatically

O-Zone announces itself on the venue LAN every five seconds: a small UDP
broadcast on port `12106` carrying the server's address, its site id, its arena
number and its clock. Listening is passive; it puts no load on the server.

**Auto mode.** With `OZONE_WS_HOST=auto` the agent connects to the address the
server announces instead of a configured one:

- It listens for at least 11 seconds (two announcements and a margin) before it
  chooses, so a second server on the LAN is always heard first, and the server
  it chooses must have been the only one heard for 11 seconds in a row.
- It refuses to guess. With more than one site or arena on the LAN, or one site
  and arena announced from two addresses, it waits and logs what it hears. Set
  `OZONE_SID` and `OZONE_ARENA` to narrow the choice to one.
- With neither set and exactly one server heard, it uses that server, pinned
  for this run only (the log says so). Set both to make the choice permanent.
- If nothing is heard it waits for as long as it takes. It never falls back to a
  guessed address; the log says what to check every five minutes, and
  `/readyz` says why it is not ready.
- It chooses once per run. If the server later moves to a new address, the
  agent restarts itself to follow it, but only after its current address has
  been silent for 60 seconds, the new one has been heard at least twice, and the
  new one answers a read-only state request. If the machine at its address
  starts announcing a different site or arena, it restarts and chooses again.
  Every poll checks this first: the poll that notices is dropped, and nothing
  more is sent to central or asked of that machine's print server.
  A restart is the same graceful exit as a **Reboot agent** command, so it
  needs a restart policy (`unless-stopped`, the Windows service's recovery).

**Which announcements are trusted.** One is used only when it was sent from the
address it announces, and that sender is on a subnet this machine is directly
connected to. One from another address is listed but never used; one from beyond
those subnets is only counted.

**Report-only listener.** With a fixed `OZONE_WS_HOST` the agent still listens
by default (`ENABLE_LIB_LISTENER=true`) and includes what it hears in its
self-report: the servers heard, their site id and arena, and the configured
server's clock. It never changes the host. If the port cannot be bound it logs
that and carries on. `ENABLE_LIB_LISTENER=false` opens no socket at all. Two
things to know:

- The agent binds the port for shared use (`SO_REUSEADDR`), on Linux and on
  Windows alike, so another program on the same machine that binds UDP `12106`
  later *without* sharing fails. If something there needs that port, set
  `ENABLE_LIB_LISTENER=false`.
- In a container on a bridge network it hears nothing: it reports listening, with
  no packets. That is harmless.

**Seeing what a machine hears.** `overwatch-agent discover [--seconds N]`
listens for N seconds (default 11, 1–60) and lists every server heard, with its
site id, arena, address, sender, packet count and clock, and whether it would be
used. It only listens: it connects to nothing. It exits 0 when a usable server
was heard, and otherwise 1 with advice. It shares the port with a running agent,
so in a container run it as `docker exec <agent> /agent discover`.

## Verify the token + endpoint

```bash
curl -i -X POST "$CENTRAL_API_URL" \
  -H "Content-Type: application/json" -H "X-Agent-Token: $AGENT_TOKEN" \
  -d '{"push_seq":1,"server_state":{"GAMENUM":1},"packs":[{"ID":1,"STATE":6,"CONNECTED":true}]}'
# expect: {"status":"ok","accepted":1}
```

## Control panel

Set `ADMIN_API_ADDR` (e.g. `0.0.0.0:8097`) and `ADMIN_API_TOKEN` to expose a small browser control panel plus a JSON API. Open
`http://<agent-host>:8097/` in a browser, enter the admin token, and you get
buttons to view the agent's status, list cached games (and their raw payloads),
trigger an idle-gated **resync**, or **purge** the cache — no curl needed.

The page itself holds no secret; the token you type is verified against the API
and sent as a bearer header on each action. Keep the admin port on the **venue
LAN only** — never expose it publicly. The JSON API is also available directly:

| Method | Path | |
|---|---|---|
| `GET` | `/api/overview` | status snapshot |
| `GET` | `/api/bus-events` | recent game server announcements (`?since=&limit=`, optional) |
| `GET` | `/api/games` | cached game metadata |
| `GET` | `/api/games/{n}` | verbatim O-Zone payload for game `n` |
| `GET` | `/api/scoreboard` | latest live scoreboard |
| `POST` | `/api/resync` | idle-gated cache refresh |
| `POST` | `/api/purge` | drop all cached games |
| `POST` | `/api/collect` | pull games from central into the cache (`?from=&to=`, optional) |

All `/api/*` calls require `Authorization: Bearer <ADMIN_API_TOKEN>`. The game
endpoints need the cache; the others work without it.

**Live scores and events for other software.** A scoreboard screen or lighting
controller on the venue's network can read `/api/scoreboard` (needs
`ENABLE_SCOREBOARD=true`) and `/api/bus-events` (on by default) once a second:

```bash
curl -s -H "Authorization: Bearer $ADMIN_API_TOKEN" http://<agent-host>:8097/api/scoreboard
curl -s -H "Authorization: Bearer $ADMIN_API_TOKEN" "http://<agent-host>:8097/api/bus-events?limit=20"
```

Every field, limit and error is in the
[API reference](https://ow2.lasertag.net.au/agent/api). The token can also clear
the cache, so give it only to software you trust.

## Health

The agent serves a health endpoint on `HEALTH_ADDR` and the binary supports a
`healthcheck` subcommand (used by the compose healthcheck):

```bash
docker compose exec agent /agent healthcheck
```

`/healthz` answers while the process runs; that is what `healthcheck` probes.
`/readyz` answers `200` once the agent has pushed telemetry to central in the
last 30 seconds (a heartbeat, below, does not count); until then its body says
why when there is a specific reason (auto mode still waiting for an
announcement, for example).

**Other programs on the game server.** O-Zone sends every client's replies to
every connection, so while another program uses its WebSocket API the agent
discards messages on every poll: replies to other clients' requests, and
messages that arrived between its own requests. That is normal. The log
explains it once, the first time it happens, and then sums it up at most once
an hour. The counts since the agent started are in every self-report as
`agent.frames`, and in `/api/overview` as `frames`: `foreign` (answered another
request), `stale` (arrived between requests), `overflow` (dropped because too
many were waiting) and `unsettled_lost` (polls that lost a message mid-poll).
Only the last one costs anything: such a poll cannot confirm the server state,
so the print server stays off-limits until a clean poll. When it grows the log
says so in a warning, at most every five minutes.

### When the game server can't be reached

Since 1.12.0 the agent keeps checking in with central while it cannot reach the
game server's WebSocket (a connect or poll fails, or in auto mode it has not
chosen a server yet). Every `IDLE_POLL_INTERVAL` it sends a heartbeat: a push
with its self-report and no telemetry (no `server_state` or `packs`), so central
shows the venue as "Game server unreachable" (central 1.60.0+) instead of the
agent as offline. The first goes 2 s after the link is lost, unless it is back
by then. At start it waits for the first failed connect, or twice
`IDLE_POLL_INTERVAL` but at most 20 s; with automatic discovery, until the 11 s
listening window has passed with no server it may choose (or 24 s if the
listener cannot start), so a normal start reports nothing. While the
game server is unreachable it also fetches commands every `SLOW_POLL_INTERVAL`
(commands that need the print server still wait). Nothing extra is sent to the
game server. The link is in every self-report as `agent.ozone_link`, and in
`/api/overview` as `ozone_link`: `state` (`connected`, `unreachable` or
`discovering`), `since`, `last_ok_at`, `last_error` (only while not connected)
and `attempts` (failed tries in a row).

### The print-server connection

Since 1.11.0 the agent keeps one connection to the print server open, instead
of connecting and disconnecting for every finished game, every cache refresh
and every check. It connects between games only, the first time something needs
the print server, and stays connected through games, but sends nothing at all
during a game: every request, and every "received" reply, waits until the game
server is between games. If the connection drops, the agent connects again on
its own between games (only once the print server has answered since it
started), waiting a little longer each time one drops soon after it opened (5
seconds, doubling to 5 minutes); a finished game or a command that needs the
print server still connects when it needs to.

The game server sends each game's results down that connection as the game
ends. When a whole game arrives (with its players and events), the agent takes
it straight away (cache, and Overwatch when `ENABLE_GAME_RESULTS` is on), so it
no longer has to ask for that game. If only part of a game arrives, the agent
takes it as word that the game has ended and asks for the whole game between
games, after `GAME_FINISH_DELAY`; so does a game whose results do not arrive
that way at all, as before. Print requests and the auto-print setting the game server sends are
for a printer: the agent prints nothing, notes them once per connection in the
log, and leaves them.

`PRINT_SERVER_KEEP_OPEN=false` goes back to a connection for each piece of
work. The connection is in every self-report's `agent.print_server`
(`connection`, `connected_since`, `connections`, `games_sent_unasked`,
`parts_sent_unasked`, `messages_left`).

### What the game server announces

The game server announces what happens during play on its message bus (TCP
12111): games starting and ending, bases hit, buttons pressed. The agent
listens, keeps the latest 10,000 announcements, sends them to central and
serves them at `GET /api/bus-events` on the admin API. Players' names and card
codes are removed before anything is kept. It only listens, so it is on by
default and safe during games; `ENABLE_BUS_EVENTS=false` turns it off. It is
separate from `ENABLE_MSG_BUS`, which decides whether the bus also controls
when the print server is used.

### A game server without a print server

Some O-Zone servers have no print server (nothing answers on `12123`). At such
a venue leave `ENABLE_GAME_RESULTS`, `ENABLE_CACHE` and `ENABLE_MSG_BUS` off.
If they are on, the agent notices (it tries to connect between games): after
`PRINT_SERVER_ABSENT_AFTER` failed connections in a row (3), spread over at least 10 minutes, it logs once that it
is treating the print server as absent, stops fetching results and refreshing
the cache, and checks again only between games: after a minute, then twice as
long after each failed check, up to `PRINT_SERVER_RECHECK_MAX` (15 minutes).
When it answers again the agent logs that once and fetches the games that were
waiting. A game that ends while a print server that answered earlier is absent
gets a check right after it; one that never answered since the agent started
is not checked after every game, and finished games are not queued for it.
A re-fetch, backfill or resync asked for from Overwatch or the control panel
always tries, still only between games, and one that fails never counts
towards treating the print server as absent. The state is in every self-report as
`agent.print_server`, and in `/api/overview` as `print_server`. The `ENABLE_*`
settings still decide whether the agent uses the print server at all.

## Build from source

```bash
go build -o overwatch-agent ./cmd/agent                               # needs Go 1.26+
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -o overwatch-agent.exe ./cmd/agent   # Windows
```

## Layout

```
cmd/agent/main.go        entrypoint, healthcheck + Windows service commands
internal/
  config/   env parsing + validation, KEY=VALUE config file
  platform/ per-OS data directory + path defaults
  logfile/  size-rotated log file
  setupui/  loopback-only configuration page (`agent setup`)
  ozone/    WebSocket client (GETSERVERSTATE, GETACTIVEPACKS, GETTEAMINFO, …)
  ozonelib/ LAN announcement listener (auto discovery, report-only listener)
  buffer/   bounded FIFO for offline batches
  push/     HTTPS client (token auth, retries)
  health/   health endpoint
  app/      main loop, signals, graceful shutdown
```
