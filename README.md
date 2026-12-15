# dbip-refresh

Refreshes a local PostgreSQL copy of the DB-IP **IP to Location + ISP** database
(MMDB edition) when you run it. It needs a paid db-ip.com subscription that includes that database.

The repo has three parts:

- **`dbip-refresh`**: downloads the database and loads it into PostgreSQL (the sections below).
- **[`dbip-api`](#lookup-api-dbip-api)**: a small HTTP service that answers lookups from the loaded copy.
- **[Command-line clients](#command-line-clients)**: `dbiplookup`, `dbip` and `dbiptable`, as scripts or shell
  functions, which query a running `dbip-api`.

```bash
cp .env.example .env      # then fill it in
go build -o dbip-refresh .
./dbip-refresh            # download the latest release if it's newer, load it, swap it in
./dbip-refresh -check     # just compare the latest release with what's loaded
```

## What a run does

1. Reads `.env` (see [Configuration](#configuration)). Creates the database if it doesn't exist.
2. Asks the db-ip account API (`https://db-ip.com/account/<key>/db/ip-to-location-isp/`) for the latest MMDB
   release. If its SHA1 matches the loaded release, it stops (after re-applying grants). `-force` reloads anyway.
3. **Bandwidth guard:** looks up the current exit IP (via db-ip's free API). If it's outside every network in
   `DBIP_ALLOWED_EGRESS`, or can't be found, it asks you to type `yes` before downloading. With no terminal it refuses unless you pass `-confirm-offnet`.
4. Downloads into `data/` (an interrupted download resumes on the next run), checks the MD5/SHA1, and decompresses it.
5. Streams every network into schema `dbip_staging`. Networks that share an MMDB record share one `location` row.
   Then it builds the indexes, the view and the lookup function.
6. Grants the `DBIP_READER_ROLE` role read access on the staging schema and checks it took. Then it swaps `dbip_staging` → `dbip`
   in one transaction, so readers never see a half-loaded copy. It grants and checks again on `dbip`, then drops
   the old copy (`-keep-previous` keeps it as `dbip_old`).
7. Logs the run to `public.dbip_refresh_log`, looks up two test IPs, and deletes the downloaded files (`-keep-files` keeps them).

`./dbip-refresh -grants-only` re-applies and checks the reader role's grants without loading anything.

## Schema (`dbip`)

| object | purpose |
|---|---|
| `dbip.network(network cidr, location_id int)` | one row per MMDB network, SP-GiST index on `network` |
| `dbip.location(id, continent_*, country_*, stateprov_code, stateprov, district, city, postal_code, latitude, longitude, time_zone, weather_code, isp, organization, asn, as_organization, connection_type, user_type, is_anycast, raw jsonb)` | flattened fields. `raw` holds the full record, with names in English only |
| `dbip.lookup_v` | the two tables joined |
| `dbip.lookup(ip inet)` | returns the matching row from `lookup_v` |
| `public.dbip_refresh_log` | history of loads (release, sha1, counts, duration) |

```sql
SELECT network, country_code, city, isp, asn FROM dbip.lookup('8.8.8.8');
SELECT raw->'traits' FROM dbip.lookup('8.8.8.8');
```

## Configuration

These are read from `.env` (copy [`.env.example`](.env.example)). A real environment variable overrides the file.

| var | |
|---|---|
| `DB-IP-ACCOUNT-KEY` (or `DBIP_ACCOUNT_KEY`) | required. Your db-ip.com account key |
| `POSTGRES_DATABASE`, `POSTGRES_USER`, `POSTGRES_PW` | required (password may be empty). The user needs `CREATEDB` the first time, unless the database already exists and the user owns it |
| `POSTGRES_HOST`, `POSTGRES_PORT` | optional, default `127.0.0.1`, `5432` |
| `DBIP_READER_ROLE` | required. An existing role that is granted read access on every refresh |
| `DBIP_READER_PW` | the reader role's password. Only the lookup API's installer uses it |
| `DBIP_API_LISTEN` | optional, default `0.0.0.0:13000`. Where the lookup API listens |
| `DBIP_ALLOWED_EGRESS` | required. Comma-separated CIDRs the download may run from without asking, e.g. `198.51.100.0/24,2001:db8::/32`. Set it to `any` to turn the guard off |

## Disk

The download is about 1.3 GB, and the extracted MMDB is the same size or more. While the new copy loads, the
old copy is still live, so the database briefly holds two copies.

## Lookup API (`dbip-api`)

A small HTTP service on port 13000 that answers lookups from the `dbip` schema. It logs in as the read-only
reader role, so scripts that call it need no database login.

> **Private networks and private use only.** The API has no key or any other authentication, and by default it
> listens on every interface (`0.0.0.0`), so anyone who can reach the port can query it. Run it only on a
> trusted private network and never expose it to the internet. DB-IP data is licensed for use by the purchaser
> only; serving lookups to third parties is outside that license.

| request | answer |
|---|---|
| `GET /{ip}` | one object in the api.db-ip.com/v2 format (see below). `404` if no network matches, `400` if the IP is invalid |
| `POST /` with a JSON array of IPs (up to 10,000) | an array in the same order. Entries for bad or unknown IPs are error objects |
| `GET /healthz` | the loaded release and a test lookup |
| `GET /` | usage help: endpoints with ready-to-run `curl` examples, every response field, errors, limits and the private-use notice. JSON, or an HTML page when opened in a browser |
| `GET /openapi.json` | OpenAPI 3.1 description, for Swagger UI, Postman and similar tools |

Lookups follow the format of the api.db-ip.com/v2 web API for every field this database has: the same names,
in the same order, with fields that have no value left out. Errors carry the same `errorCode` and `error`
properties, plus the `ipAddress` they are about. Differences from the web API:

- **Not available:** `currencyCode`, `currencyName`, `phonePrefix`, `languages`, `linkType`, `isCrawler`,
  `crawlerName`, `isProxy`, `proxyType`, `threatLevel` and `threatDetails`. They are not in the Location + ISP
  database.
- **`asName`** is the AS organization name (e.g. `Charter Communications LLC`), not the AS handle the web API
  gives (`TWC-10796-MIDWEST`).
- **`usageType`** is mapped from the database's user type: `business` → `corporate`, `hosting` → `hosting`,
  `residential` and `cellular` → `consumer`.

Add `?pretty` to any request for indented JSON. Add `?full` to a lookup (GET or POST) for extra fields after
the standard ones: `network`, `connectionType`, `userType` (before mapping), the GeoNames IDs of the continent,
country, state and district, `districtCode`, and the full `raw` MMDB record.

To install it, set `DBIP_READER_PW` (and optionally `DBIP_API_LISTEN`) in `.env`, then run:

```bash
deploy/install-api.sh               # checks the reader login, builds, installs with sudo, starts, checks /healthz
curl -s localhost:13000/8.8.8.8?pretty
deploy/install-api.sh --uninstall   # removes it again
```

The installer copies only the connection settings and the reader password into `/etc/dbip-api.env` (root,
mode 600), and installs `/usr/local/bin/dbip-api` and the `dbip-api` systemd unit. Re-run it to upgrade or to
apply changed settings.

After a refresh the service serves the new release right away; it needs no restart.

## Command-line clients

Three commands query a running `dbip-api` from the shell. Each sends all its IPs in one batch request, and
with `-` pulls IPs out of text on stdin (`grep ... access.log | dbip -`). They need `curl` and `jq`.

| command | output |
|---|---|
| `dbiplookup [-f] IP...` | JSON object per IP, in the api.db-ip.com/v2 format (`-f` adds the extra fields) |
| `dbip IP...` | one-line summary per IP |
| `dbiptable IP...` | markdown table, one row per IP |

They come in two forms with the same output:

- **Scripts** in [`scripts/`](scripts/): link them into your `PATH`.
- **Shell functions**: paste the block from [`scripts/README.md`](scripts/README.md#option-2-shell-functions)
  into `~/.bashrc` or `~/.zshrc`.

> **You must point them at your own API server before they work.** Set `DBIP_API_URL` to the base URL of a
> running `dbip-api`, e.g. `http://127.0.0.1:13000` on the same host or `http://<server>:13000` from
> elsewhere on your network. For the scripts, set it in the settings block at the top of
> `scripts/dbiplookup` or export it in your shell profile; for the functions, edit the line at the top of the
> pasted block. Both stop with a message until it is set. Nothing in this repo points at a live
> server.

[`scripts/README.md`](scripts/README.md) has the full setup steps, the function code, exit codes and
differences between the two forms.
