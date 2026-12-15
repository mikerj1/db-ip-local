#!/usr/bin/env bash
# install-api.sh - build dbip-api and install it as a systemd service.
#
#   deploy/install-api.sh              # build, install (or upgrade) and start
#   deploy/install-api.sh --uninstall  # stop, disable and remove everything it installed
#
# Settings come from the repo's .env (see .env.example):
#   POSTGRES_HOST, POSTGRES_PORT, POSTGRES_DATABASE   where the data lives
#   DBIP_READER_ROLE, DBIP_READER_PW                  the read-only login the service uses
#   DBIP_API_LISTEN                                   optional, default 0.0.0.0:13000
# Only those values are copied to /etc/dbip-api.env (root, mode 600); the writer
# password and the db-ip account key stay in .env. Run as a normal user: the
# privileged steps use sudo.
#
# The service has no API key or other authentication, and by default listens on
# every interface. Install it only on a private network, for private use; do not
# expose it to the internet. DB-IP data is licensed for use by the purchaser only.
set -euo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
envfile=${ENV_FILE:-$repo/.env}
bin=/usr/local/bin/dbip-api
unit=/etc/systemd/system/dbip-api.service
svcenv=/etc/dbip-api.env

die() { echo "install-api: $*" >&2; exit 1; }

if [[ ${1:-} == --uninstall ]]; then
  sudo systemctl disable --now dbip-api 2>/dev/null || true
  sudo rm -f "$unit" "$bin" "$svcenv"
  sudo systemctl daemon-reload
  echo "dbip-api removed"
  exit 0
fi
[[ $# -eq 0 ]] || die "usage: $0 [--uninstall]"

# Read KEY=VALUE lines the way dbip-refresh does (no shell sourcing: some keys
# contain dashes). Later lines win; a real environment variable overrides.
[[ -r $envfile ]] || die "cannot read $envfile (copy .env.example and fill it in)"
declare -A cfg
while IFS= read -r line || [[ -n $line ]]; do
  line=${line#"${line%%[![:space:]]*}"}
  [[ -z $line || $line == \#* ]] && continue
  line=${line#export }
  [[ $line == *=* ]] || continue
  k=${line%%=*}; v=${line#*=}
  k=${k%"${k##*[![:space:]]}"}; v=${v#"${v%%[![:space:]]*}"}; v=${v%"${v##*[![:space:]]}"}
  if [[ ${#v} -ge 2 && ( ($v == \"*\" ) || ($v == \'*\') ) ]]; then v=${v:1:-1}; fi
  cfg[$k]=$v
done <"$envfile"
get() { local e=${!1:-}; [[ -n $e ]] && echo "$e" || echo "${cfg[$1]:-$2}"; }

host=$(get POSTGRES_HOST 127.0.0.1)
port=$(get POSTGRES_PORT 5432)
db=$(get POSTGRES_DATABASE "")
user=$(get DBIP_READER_ROLE "")
pw=$(get DBIP_READER_PW "")
listen=$(get DBIP_API_LISTEN 0.0.0.0:13000)
[[ -n $db ]]   || die "POSTGRES_DATABASE is not set in $envfile"
[[ -n $user ]] || die "DBIP_READER_ROLE is not set in $envfile"
[[ -n $pw ]]   || die "DBIP_READER_PW is not set in $envfile"

# Check the login works before touching the system.
if command -v psql >/dev/null; then
  echo "checking $user@$host:$port/$db ..."
  PGPASSWORD=$pw psql -h "$host" -p "$port" -U "$user" -d "$db" -XAtq -v ON_ERROR_STOP=1 \
    -c "SELECT 1 FROM dbip.lookup('8.8.8.8')" >/dev/null ||
    die "the reader login failed: check DBIP_READER_ROLE / DBIP_READER_PW in $envfile"
fi

tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
echo "building dbip-api ..."
(cd "$repo" && go build -trimpath -o "$tmp/dbip-api" ./cmd/dbip-api)

# systemd EnvironmentFile: double-quoted values, with \ and " escaped.
q() { local s=${1//\\/\\\\}; s=${s//\"/\\\"}; printf '"%s"' "$s"; }
(umask 077; {
  echo "# Written by deploy/install-api.sh from $envfile on $(date -Is). Re-run it to change."
  echo "DBIP_API_LISTEN=$(q "$listen")"
  echo "PGHOST=$(q "$host")"
  echo "PGPORT=$(q "$port")"
  echo "PGDATABASE=$(q "$db")"
  echo "PGUSER=$(q "$user")"
  echo "PGPASSWORD=$(q "$pw")"
} >"$tmp/dbip-api.env")

echo "installing (sudo) ..."
sudo install -o root -g root -m 755 "$tmp/dbip-api" "$bin"
sudo install -o root -g root -m 600 "$tmp/dbip-api.env" "$svcenv"
sudo install -o root -g root -m 644 "$repo/deploy/dbip-api.service" "$unit"
sudo systemctl daemon-reload
sudo systemctl enable dbip-api >/dev/null 2>&1
sudo systemctl restart dbip-api

# Wait for it to answer.
hp=${listen##*:}; hh=${listen%:*}; [[ $hh == 0.0.0.0 || $hh == "[::]" || -z $hh ]] && hh=127.0.0.1
for _ in $(seq 20); do
  if out=$(curl -sf "http://$hh:$hp/healthz" 2>/dev/null); then
    echo "dbip-api is running on $listen: $out"
    exit 0
  fi
  sleep 0.5
done
sudo journalctl -u dbip-api -n 20 --no-pager >&2 || true
die "dbip-api did not answer on http://$hh:$hp/healthz"
