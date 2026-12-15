# dbip-refresh

Refreshes a local PostgreSQL copy of the DB-IP **IP to Location + ISP** database
(MMDB edition) when you run it. It needs a paid db-ip.com subscription that includes that database.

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
| `dbip.network(network cidr, location_id int)` | one row per MMDB network, GiST index on `network` |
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
| `DBIP_ALLOWED_EGRESS` | required. Comma-separated CIDRs the download may run from without asking, e.g. `203.0.113.0/24,2001:db8::/32`. Set it to `any` to turn the guard off |

## Disk

The download is about 1.3 GB, and the extracted MMDB is the same size or more. While the new copy loads, the
old copy is still live, so the database briefly holds two copies.
