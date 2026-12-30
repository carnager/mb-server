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
| `artist?query=`, `release?query=`, `release-group?query=` | done |
| Download of the data, weekly updates | done |

All paths are below `/ws/2/`. What the server cannot answer, it refuses with
status 400 instead of leaving something out.

Searches take words and `"phrases"` joined by `AND`, after an optional field:
`artist`, `name`, `alias` and `sortname` for artists; `release`, `artist` and
`tracks` for releases; `releasegroup`, `release` and `artist` for release groups,
which are found by the titles of their releases. Accents and case do not matter. Artists are also found by
the names they were credited as; of several with the same name, the one with the
most albums comes first. Release editions are listed oldest first.

Lists are in the official order. The official server then sorts each page by
MBID; this one does not.

`collections` is accepted but always empty; collections are not in the dumps.

## Setup

On Arch Linux, with the package `mb-server-git` (`packaging/arch`):

    sudo systemctl enable --now mb-server

Anywhere else:

    CGO_ENABLED=0 go build -o mb-server .
    ./mb-server serve

The first start downloads the newest data from MetaBrainz (9 GB), checks it and
builds the database, which takes ten minutes or more after the download. Until
then every request is answered with how far it is, such as `curl localhost:5000`
or a browser, and the log says it twice a minute (`journalctl -fu mb-server`). An interrupted download is continued. It takes
45 GB of free space on an SSD, of which 26 GB stay in use.

    curl 'http://127.0.0.1:5000/ws/2/artist?query=artist:radiohead&limit=1'

The service keeps its data in `/var/lib/mb-server`, a server started by hand in
`data`, or next to the file given with `-db`.

### Other computers

It listens on `127.0.0.1:5000`. For other computers, put
`MB_SERVER_LISTEN=0.0.0.0:5000` into `/etc/mb-server.env` and restart it. There
is no password: keep it inside your own network.

## Updates

Without doing anything, the data is downloaded anew every four weeks. Requests
are answered from the old data meanwhile; both need space for that time.

For small weekly updates instead, get a MetaBrainz supporter token, free for
personal use: sign up as a non-commercial supporter at
<https://metabrainz.org/supporters/account-type>, then create the access token
in the supporter profile at <https://metabrainz.org/profile>. The token of an
"application" is something else. Put it into a file named `token` next to the
database and restart the server:

    sudo install -o mb-server -m 600 /path/to/token /var/lib/mb-server/token
    sudo systemctl restart mb-server

An update is applied as a whole or not at all, and after a pause the server
catches up from where it was. About once a year MusicBrainz changes its schema.
The data then stays as it is until mb-server is updated, and the new version
gets new data by itself.

## Dumps you already have

    ./mb-server import -dumps data/dumps -db data/mb.db

builds the database from `mbdump.tar.bz2`, `mbdump-derived.tar.bz2` and
`mbdump-cover-art-archive.tar.bz2` of the same export. Stop the server first.

## Clients

- **dropwatch**: settings → musicbrainz → Server.
- **Melody**: Settings › Metadata services › MusicBrainz.
- **audiodump**: `AUDIODUMP_MB_URL=http://server:5000/ws/2` in its environment.

## Development

`internal/schema/tables.txt` lists the imported tables and columns. It was
written for MusicBrainz schema 31; the importer refuses other versions.

`tools/compare.py` shows how our answers differ from saved official ones:

    tools/compare.py official.json 'http://127.0.0.1:5000/ws/2/release/<mbid>?inc=...'
