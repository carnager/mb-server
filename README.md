# mb-server

A small MusicBrainz API server: one Go binary, one SQLite file. It answers the
read-only JSON part of the official web service (`/ws/2`) from the public
database dumps, without PostgreSQL, Solr, Redis or RabbitMQ.

There is no website, no accounts, no editing and no XML.

## Status

| Part | State |
|---|---|
| Import of the dumps | done |
| `release/<mbid>` with every `inc` | done |
| `artist/<mbid>`, `release-group/<mbid>` with aliases, annotation, genres, tags, ratings and relations | done |
| `release-group?artist=`, `release?artist=`, `release?release-group=` with `type`, `status`, `limit` and `offset` | done |
| `discid/<id>`, with `toc=` as a fallback by track lengths (`media-format=all` adds digital releases); no CD stubs | done |
| `artist?query=`, `release?query=` | done |
| Weekly updates | done |

All paths are below `/ws/2/`. What the server cannot answer, it refuses with
status 400 instead of leaving something out.

Searches take words and `"phrases"` joined by `AND`, after an optional field:
`artist`, `name`, `alias` and `sortname` for artists; `release`, `artist` and
`tracks` for releases. Accents and case do not matter. Artists are also found by
the names they were credited as; of several with the same name, the one with the
most albums comes first. Release editions are listed oldest first.

Lists are in the official order. The official server then sorts each page by
MBID; this one does not.

`collections` is accepted but always empty; collections are not in the dumps.

## Setup

Download these three files from the newest directory in
<https://data.metabrainz.org/pub/musicbrainz/data/fullexport/> into
`data/dumps`, all from the same export, and check them against `SHA256SUMS`:

    mbdump.tar.bz2  mbdump-derived.tar.bz2  mbdump-cover-art-archive.tar.bz2

Then:

    go build -o mb-server .
    ./mb-server import
    ./mb-server serve -listen 127.0.0.1:5000
    curl 'http://127.0.0.1:5000/ws/2/release/<mbid>?inc=recordings'

An import writes to `data/mb.db.importing` and replaces `data/mb.db` only when
it is complete. Restart the server afterwards. The dumps can be deleted.

## Weekly updates

MetaBrainz publishes what changed every hour. Downloading that needs an access
token, free for personal use: sign up as a non-commercial user at
<https://metabrainz.org/supporters/account-type>, then create the token on
<https://metabrainz.org/profile>. Put it into a file named `token` next to the
database and restart the server, which then applies everything new whenever its
data is a week old. That takes some minutes, and lookups go on meanwhile.

An update is applied as a whole or not at all, and after a pause the server
catches up from where it was. Only a new MusicBrainz schema, about once a year,
needs a newer mb-server and a new import; until then the log says so and the
data stays as it is.

## As a service

The Arch package `mb-server-git` (`packaging/arch`) brings a system service with
its data in `/var/lib/mb-server`. Import as its user, or put a finished `mb.db`
there, then start it:

    sudo -u mb-server mb-server import -dumps /path/to/dumps -db /var/lib/mb-server/mb.db
    sudo install -o mb-server -m 600 /path/to/token /var/lib/mb-server/token
    sudo systemctl enable --now mb-server

It listens on `127.0.0.1:5000`. For other computers, put
`MB_SERVER_LISTEN=0.0.0.0:5000` into `/etc/mb-server.env`. There is no password:
keep it inside your own network.

## Clients

- **dropwatch**: settings → musicbrainz → Server.
- **Melody**: Settings › Metadata services › MusicBrainz.
- **audiodump**: `AUDIODUMP_MB_URL=http://server:5000/ws/2` in its environment.

## Development

`internal/schema/tables.txt` lists the imported tables and columns. It was
written for MusicBrainz schema 31; the importer refuses other versions.

`tools/compare.py` shows how our answers differ from saved official ones:

    tools/compare.py official.json 'http://127.0.0.1:5000/ws/2/release/<mbid>?inc=...'
