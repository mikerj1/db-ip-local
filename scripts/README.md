# dbip-api clients

Three ways to query a [dbip-api](../README.md#lookup-api-dbip-api) service from the shell:

| command | output |
|---|---|
| `dbiplookup IP...` | full JSON object per IP (API-style fields, `network`, `raw` record) |
| `dbip IP...` | one-line summary per IP |
| `dbiptable IP...` | markdown table, one row per IP |

All three send every IP in one batch request, and accept `-` to pull IPs out of text on stdin
(`grep ... access.log | dbip -`). They need `curl` and `jq`.

> dbip-api has no API key or other authentication. It is for private networks and private use only.
> DB-IP data is licensed for use by the purchaser only.

You can use either the scripts in this folder or the shell functions below. They behave the same.

## Option 1: scripts

1. Set `DBIP_API_URL` in the settings block at the top of `dbiplookup`, or export it in your shell profile.
2. Put them on your `PATH`:

   ```bash
   ln -s "$PWD"/{dbiplookup,dbip,dbiptable} ~/.local/bin/
   ```

`dbip` and `dbiptable` are symlinks to `dbiplookup`; the name it is run under picks the output.

## Option 2: shell functions

Paste this into `~/.bashrc` or `~/.zshrc` (it is plain POSIX shell, so other shells work too), set
`DBIP_API_URL`, and open a new shell. Functions take precedence over scripts of the same name.

```sh
# ---- dbip-api lookup functions ----------------------------------------------
# Customize before use: the base URL of your dbip-api service.
DBIP_API_URL="http://127.0.0.1:13000"

# POST the IPs given as arguments (or found in stdin, with -) as one batch,
# then format the JSON array the API returns with the jq program in $1.
# Returns 2 on usage errors, curl's status if the request fails, and 1 if
# any IP was invalid or not found.
_dbip_run() {
  _dbip_fmt=$1; shift
  _dbip_out=$(_dbip_batch "$@") || { _dbip_rc=$?; [ -n "$_dbip_out" ] && echo "$_dbip_out" >&2; return "$_dbip_rc"; }
  printf '%s\n' "$_dbip_out" | jq -r "$_dbip_fmt" &&
    printf '%s\n' "$_dbip_out" | jq -e 'all(.error == null)' >/dev/null
}

_dbip_batch() {
  if [ "$#" -eq 0 ]; then
    echo "usage: ${_dbip_cmd:-dbip} IP... (or - to read IPs from stdin)" >&2
    return 2
  fi
  if [ "$1" = "-" ]; then
    grep -Eo '[0-9a-fA-F:.]+' | grep -E '[.:]'
  else
    printf '%s\n' "$@"
  fi | jq -R . | jq -sc . |
    curl -sS --fail-with-body -X POST -H 'Content-Type: application/json' \
      --data-binary @- "${DBIP_API_URL%/}/"
}

# Full JSON, one object per IP.
dbiplookup() {
  _dbip_cmd=dbiplookup _dbip_run '.[]' "$@"
}

# One-line summary per IP.
dbip() {
  _dbip_cmd=dbip _dbip_run '.[] | if .error then "\(.ipAddress) - \(.error)" else
    "\(.ipAddress) - Location: \"\(.countryName // "-"), \(.stateProv // "-"), \(.district // "-"), \(.city // "-")\", asName: \(.asName // "-"), ISP: \(.isp // "-"), Organization: \(.organization // "-")" end' "$@"
}

# Markdown table, one row per IP.
dbiptable() {
  [ "$#" -gt 0 ] || { _dbip_cmd=dbiptable _dbip_batch; return; }
  echo '| ipAddress | country | stateProv | district | city | asName | isp | organization | usageType |'
  echo '| --------- | ------- | --------- | -------- | ---- | ------ | --- | ------------ | --------- |'
  _dbip_cmd=dbiptable _dbip_run 'def c: (. // "-") | tostring | gsub("\\|"; "\\|");
    .[] | if .error then "| \(.ipAddress | c) | \(.error) | | | | | | | |" else
    "| " + ([.ipAddress, .countryName, .stateProv, .district, .city, .asName, .isp, .organization, .usageType]
            | map(c) | join(" | ")) + " |" end' "$@"
}
# -----------------------------------------------------------------------------
```

Then:

```console
$ dbip 1.1.1.1
1.1.1.1 - Location: "Australia, New South Wales, -, Sydney", asName: Cloudflare, Inc., ISP: Cloudflare, Inc., Organization: -
$ dbiplookup 8.8.8.8 | jq -r .city
Mountain View
$ dbiptable 1.1.1.1 8.8.8.8
```

### Differences from the scripts

- With no arguments the functions print usage instead of reading stdin, so they never sit waiting on
  the terminal. Use `-` to read stdin.
- Exit status: 1 if any IP is invalid or not found and 2 for a usage error, as with the scripts. If
  the request itself fails, the functions return curl's status (7 when the API can't be reached, 22 for
  an HTTP error such as a too-large batch), where the scripts return 1.
- The functions use a few global helper variables, all prefixed `_dbip_`.

### Name clash

If you already have a `dbip` function or alias, for example one that calls the db-ip.com web API,
rename one of the two. The last definition in your shell profile wins.

## Raw API

The service documents itself: `curl -s http://<host>:13000/` for help (or open it in a browser) and
`/openapi.json` for an OpenAPI 3.1 description.
