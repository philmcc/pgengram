#!/usr/bin/env bash
# Disposable local PostgreSQL clusters for the integration and isolation
# suites. Loopback only, random generated password, TLS enabled with the
# image's self-signed certificate. Their data volumes are removed with them.
# Never reads DATABASE_URL.
#
#   scripts/testpg.sh up <major> [cluster_count] [pooler]
#                                                  start and write the cluster file;
#                                                  with "pooler", put a PgBouncer in
#                                                  transaction mode in front of each
#                                                  cluster for every non-admin login
#   scripts/testpg.sh down                         remove every pgengram test cluster
set -euo pipefail

# Set this to run the tests of two checkouts side by side. For two sets in one
# checkout, give each its own PGENGRAM_TEST_STATE_DIR too: it holds the cluster
# file, which `make verify CLUSTER_FILE=...` then reads.
name_prefix="${PGENGRAM_TEST_PREFIX:-pgengram-test}"

repository_root="$(cd "$(dirname "$0")/.." && pwd)"
state_directory="${PGENGRAM_TEST_STATE_DIR:-${repository_root}/.local/testpg}"
cluster_file="${state_directory}/clusters.json"

command -v docker >/dev/null || { echo "docker is required for the disposable PostgreSQL harness" >&2; exit 1; }

down() {
  local container_ids
  container_ids="$(docker ps -aq --filter "label=pgengram.test=${name_prefix}")"
  if [ -n "${container_ids}" ]; then
    # shellcheck disable=SC2086
    docker rm -f -v ${container_ids} >/dev/null
  fi
  docker network rm ${name_prefix}-net >/dev/null 2>&1 || true
  rm -f "${cluster_file}"
}

pooler_image="pgengram-test-pgbouncer"

# The pooler image is the official postgres image plus the pgbouncer package
# from the PostgreSQL apt repository that image already trusts.
build_pooler_image() {
  docker image inspect "${pooler_image}" >/dev/null 2>&1 && return 0
  printf 'FROM postgres:17\nRUN apt-get update && apt-get install -y --no-install-recommends pgbouncer && rm -rf /var/lib/apt/lists/*\n' \
    | docker build -q -t "${pooler_image}" - >/dev/null
}

# start_pooler <pooler_container> <postgres_container> <password>
# Transaction pooling, named prepared statements switched off, each client
# login passed through to the server as itself (looked up with auth_query).
start_pooler() {
  docker run -d --rm --name "$1" --label pgengram.test=${name_prefix} --network ${name_prefix}-net --user postgres \
    -e UPSTREAM_HOST="$2" -e UPSTREAM_PASSWORD="$3" \
    -p 127.0.0.1::6432 --entrypoint sh "${pooler_image}" -c '
      umask 077
      printf "\"postgres\" \"%s\"\n" "${UPSTREAM_PASSWORD}" > /tmp/userlist.txt
      cat > /tmp/pgbouncer.ini <<INI
[databases]
* = host=${UPSTREAM_HOST} port=5432 auth_user=postgres
[pgbouncer]
listen_addr = 0.0.0.0
listen_port = 6432
unix_socket_dir =
auth_type = scram-sha-256
auth_file = /tmp/userlist.txt
auth_query = SELECT rolname, CASE WHEN rolvaliduntil < now() THEN NULL ELSE rolpassword END FROM pg_authid WHERE rolname = \$1 AND rolcanlogin
pool_mode = transaction
max_prepared_statements = 0
max_client_conn = 2000
default_pool_size = 4
server_tls_sslmode = disable
ignore_startup_parameters = extra_float_digits
INI
      exec pgbouncer /tmp/pgbouncer.ini' >/dev/null
}

up() {
  local postgres_major="$1" cluster_count="${2:-2}" with_pooler="${3:-}"
  down
  local network_arguments=""
  if [ "${with_pooler}" = "pooler" ]; then
    build_pooler_image
    docker network create --label pgengram.test=${name_prefix} ${name_prefix}-net >/dev/null
    network_arguments="--network ${name_prefix}-net"
  fi
  mkdir -p "${state_directory}"
  chmod 700 "${state_directory}"
  local generated_password
  generated_password="$(LC_ALL=C tr -dc 'A-Za-z0-9' </dev/urandom | head -c 32 || true)"
  local entries="" index container_name host_port
  for index in $(seq 1 "${cluster_count}"); do
    container_name="${name_prefix}-${postgres_major}-${index}"
    # shellcheck disable=SC2086
    docker run -d --rm --name "${container_name}" --label pgengram.test=${name_prefix} ${network_arguments} \
      -e POSTGRES_PASSWORD="${generated_password}" \
      -p 127.0.0.1::5432 "postgres:${postgres_major}" \
      -c ssl=on \
      -c ssl_cert_file=/etc/ssl/certs/ssl-cert-snakeoil.pem \
      -c ssl_key_file=/etc/ssl/private/ssl-cert-snakeoil.key \
      -c max_connections=200 >/dev/null
    host_port="$(docker port "${container_name}" 5432/tcp | head -1 | sed 's/.*://')"
    local pooler_field=""
    if [ "${with_pooler}" = "pooler" ]; then
      start_pooler "${container_name}-pooler" "${container_name}" "${generated_password}"
      pooler_field=",\"pooler_port\":$(docker port "${container_name}-pooler" 6432/tcp | head -1 | sed 's/.*://')"
    fi
    entries="${entries}${entries:+,}{\"name\":\"${container_name}\",\"host\":\"127.0.0.1\",\"port\":${host_port},\"user\":\"postgres\",\"password\":\"${generated_password}\",\"major\":${postgres_major}${pooler_field}}"
  done
  (umask 077 && printf '[%s]\n' "${entries}" > "${cluster_file}")
  for index in $(seq 1 "${cluster_count}"); do
    container_name="${name_prefix}-${postgres_major}-${index}"
    local attempt=0
    # The image restarts once after initdb; require a TCP-ready server.
    until docker exec "${container_name}" pg_isready -q -h 127.0.0.1 -U postgres 2>/dev/null \
          && docker exec "${container_name}" psql -q -h 127.0.0.1 -U postgres -c 'select 1' >/dev/null 2>&1; do
      attempt=$((attempt + 1))
      if [ "${attempt}" -gt 120 ]; then echo "cluster ${container_name} did not become ready" >&2; exit 1; fi
      sleep 0.5
    done
  done
  echo "started ${cluster_count} PostgreSQL ${postgres_major} cluster(s) on loopback; cluster file: ${cluster_file#"${repository_root}/"}"
}

case "${1:-}" in
  up) shift; up "$@" ;;
  down) down ;;
  *) echo "usage: scripts/testpg.sh up <major> [cluster_count] [pooler] | down" >&2; exit 2 ;;
esac
