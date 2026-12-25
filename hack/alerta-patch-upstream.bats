#!/usr/bin/env bats

load test_helper

# The fixtures are the upstream alerta-web 9.1.4 docker-entrypoint.sh and
# nginx.conf.j2 byte for byte, so they match the pins in the script.
SCRIPT="packages/system/monitoring/images/alerta/patch-upstream.sh"

write_fixtures() {
  cat >"${BATS_TEST_TMPDIR}/docker-entrypoint.sh" <<'ENTRYPOINT'
#!/bin/bash
set -e

JINJA2="import os, sys, jinja2; sys.stdout.write(jinja2.Template(sys.stdin.read()).render(env=os.environ)+'\n')"

ALERTA_CONF_FILE=${ALERTA_CONF_FILE:-/app/alerta.conf}
ALERTA_SVR_CONF_FILE=${ALERTA_SVR_CONF_FILE:-/app/alertad.conf}
ALERTA_WEB_CONF_FILE=${ALERTA_WEB_CONF_FILE:-/web/config.json}
NGINX_CONF_FILE=/app/nginx.conf
UWSGI_CONF_FILE=/app/uwsgi.ini
SUPERVISORD_CONF_FILE=/app/supervisord.conf

ADMIN_USER=${ADMIN_USERS%%,*}
ADMIN_PASSWORD=${ADMIN_PASSWORD:-alerta}
MAXAGE=${ADMIN_KEY_MAXAGE:-315360000}  # default=10 years

# Generate minimal server config, if not supplied
if [ ! -f "${ALERTA_SVR_CONF_FILE}" ]; then
  echo "# Create server configuration file."
  if [ -z "${SECRET_KEY}" ] && ! grep -Eqs '^[[:space:]]*SECRET_KEY[[:space:]]*=' /etc/alertad.conf; then
    export SECRET_KEY=$(< /dev/urandom tr -dc A-Za-z0-9_\!\@\#\$\%\^\&\*\(\)-+= | head -c 32)
  fi
  python3 -c "${JINJA2}" < ${ALERTA_SVR_CONF_FILE}.j2 >${ALERTA_SVR_CONF_FILE}
  unset SECRET_KEY
fi

# Init admin users and API keys
if [ -n "${ADMIN_USERS}" ]; then
  echo "# Create admin users."
  alertad user --all --password "${ADMIN_PASSWORD}" || true
  echo "# Create admin API keys."
  alertad key --all

  # Create user-defined API key, if required
  if [ -n "${ADMIN_KEY}" ]; then
    echo "# Create user-defined admin API key."
    alertad key --username "${ADMIN_USER}" --key "${ADMIN_KEY}" --duration "${MAXAGE}" || true
  fi
fi

# Generate minimal client config, if not supplied
if [ ! -f "${ALERTA_CONF_FILE}" ]; then
  # Add API key to client config, if required
  if [ "${AUTH_REQUIRED,,}" == "true" ]; then
    echo "# Auth enabled; add admin API key to client configuration."
    HOUSEKEEPING_SCOPES="--scope read --scope write:alerts --scope admin:management"
    if grep -qE 'CUSTOMER_VIEWS.*=.*True' ${ALERTA_SVR_CONF_FILE};then
      HOUSEKEEPING_SCOPES="--scope admin:alerts ${HOUSEKEEPING_SCOPES}"
    fi
    export API_KEY=$(alertad key \
    --username "${ADMIN_USER}" \
    ${HOUSEKEEPING_SCOPES} \
    --duration "${MAXAGE}" \
    --text "Housekeeping")
  fi
  echo "# Create client configuration file."
  python3 -c "${JINJA2}" < ${ALERTA_CONF_FILE}.j2 >${ALERTA_CONF_FILE}
fi

# Generate supervisord config, if not supplied
if [ ! -f "${SUPERVISORD_CONF_FILE}" ]; then
  echo "# Create supervisord configuration file."
  python3 -c "${JINJA2}" < ${SUPERVISORD_CONF_FILE}.j2 >${SUPERVISORD_CONF_FILE}
fi

# Generate nginx config, if not supplied.
if [ ! -f "${NGINX_CONF_FILE}" ]; then
  echo "# Create nginx configuration file."
  python3 -c "${JINJA2}" < ${NGINX_CONF_FILE}.j2 >${NGINX_CONF_FILE}
fi
nginx -t -c ${NGINX_CONF_FILE}

# Generate uWSGI config, if not supplied.
if [ ! -f "${UWSGI_CONF_FILE}" ]; then
  echo "# Create uWSGI configuration file."
  python3 -c "${JINJA2}" < ${UWSGI_CONF_FILE}.j2 >${UWSGI_CONF_FILE}
fi

# Generate web config, if not supplied.
if [ ! -f "${ALERTA_WEB_CONF_FILE}" ]; then
  echo "# Create web configuration file."
  python3 -c "${JINJA2}" < ${ALERTA_WEB_CONF_FILE}.j2 >${ALERTA_WEB_CONF_FILE}
fi

echo
echo '# Checking versions.'
echo Alerta Server ${SERVER_VERSION}
echo Alerta Client ${CLIENT_VERSION}
echo Alerta WebUI  ${WEBUI_VERSION}

nginx -v
echo uwsgi $(uwsgi --version)
mongosh --version
psql --version
python3 --version
/venv/bin/pip list

echo
echo 'Alerta init process complete; ready for start up.'
echo

exec "$@"
ENTRYPOINT
  chmod 0755 "${BATS_TEST_TMPDIR}/docker-entrypoint.sh"
  cat >"${BATS_TEST_TMPDIR}/nginx.conf.j2" <<'NGINX'

worker_processes {{ env.NGINX_WORKER_PROCESSES }};
pid /tmp/nginx.pid;

daemon off;
{%- if env.DEBUG %}
error_log /dev/stderr debug;
{%- else %}
error_log /dev/stderr {{ env.LOG_LEVEL|lower or 'warn' }};
{%- endif %}

events {
    worker_connections {{ env.NGINX_WORKER_CONNECTIONS }};
}

http {
    client_body_temp_path /tmp/client_body;
    fastcgi_temp_path /tmp/fastcgi_temp;
    proxy_temp_path /tmp/proxy_temp;
    scgi_temp_path /tmp/scgi_temp;
    uwsgi_temp_path /tmp/uwsgi_temp;

    include /etc/nginx/mime.types;

    server_tokens off;

    gzip on;
    gzip_disable "msie6";
    client_max_body_size {{ env.NGINX_MAX_BODY_SIZE or '2M' }};

    log_format main '$remote_addr - $remote_user [$time_local] '
        '"$request" $status $body_bytes_sent '
        '"$http_referer" "$http_user_agent" - $request_time '
        'x_forwarded_for=$http_x_forwarded_for host=$host '
        '$request_id $sent_http_x_request_id';

    default_type application/octet-stream;

    upstream backend {
        server 127.0.0.1:29000;
    }

    server {
        listen 8080 default_server;
        {%- if env.ENABLE_IPV6 is defined and env.ENABLE_IPV6|lower == 'true' %}
        listen [::]:8080 default_server;
        {%- endif %}

        access_log /dev/stdout main;

        location /api {
            include /etc/nginx/uwsgi_params;
            uwsgi_pass backend;

            uwsgi_param Host $host;
            uwsgi_param X-Real-IP $remote_addr;
            uwsgi_param X-Forwarded-For $proxy_add_x_forwarded_for;
            uwsgi_param X-Forwarded-Proto $http_x_forwarded_proto;
        }

        root /web;
        index index.html;
        location / {
            try_files $uri $uri/ /index.html;
        }
    }
}
NGINX
}

# A copy of the script pinned to the given files, for checks that sit behind
# the pins.
repin() {
  local entrypoint_sum nginx_sum
  entrypoint_sum=$(sha256sum <"$1" | cut -d' ' -f1)
  nginx_sum=$(sha256sum <"$2" | cut -d' ' -f1)
  sed -e "s/^pin \"\$entrypoint\" [0-9a-f]*$/pin \"\$entrypoint\" ${entrypoint_sum}/" \
    -e "s/^pin \"\$nginx_conf\" [0-9a-f]*$/pin \"\$nginx_conf\" ${nginx_sum}/" \
    "${SCRIPT}" >"${BATS_TEST_TMPDIR}/repinned.sh"
  grep -qx "pin \"\\\$entrypoint\" ${entrypoint_sum}" "${BATS_TEST_TMPDIR}/repinned.sh"
  grep -qx "pin \"\\\$nginx_conf\" ${nginx_sum}" "${BATS_TEST_TMPDIR}/repinned.sh"
}

@test "the entrypoint no longer prints the admin API keys" {
  write_fixtures
  sh "${SCRIPT}" "${BATS_TEST_TMPDIR}/docker-entrypoint.sh" "${BATS_TEST_TMPDIR}/nginx.conf.j2"

  grep -qx '  alertad key --all >/dev/null' "${BATS_TEST_TMPDIR}/docker-entrypoint.sh"
  grep -qx '    alertad key --username "${ADMIN_USER}" --key "${ADMIN_KEY}" --duration "${MAXAGE}" >/dev/null || true' \
    "${BATS_TEST_TMPDIR}/docker-entrypoint.sh"
  [ -x "${BATS_TEST_TMPDIR}/docker-entrypoint.sh" ]
}

@test "the entrypoint syncs the admin password right after creating admin users" {
  write_fixtures
  sh "${SCRIPT}" "${BATS_TEST_TMPDIR}/docker-entrypoint.sh" "${BATS_TEST_TMPDIR}/nginx.conf.j2"

  run grep -A1 -x '  alertad user --all --password "${ADMIN_PASSWORD}" || true' "${BATS_TEST_TMPDIR}/docker-entrypoint.sh"
  [ "${status}" -eq 0 ]
  [ "${lines[1]}" = '  /venv/bin/python /app/sync-admin-password.py' ]
}

@test "nginx logs the request line with the api-key parameter masked" {
  write_fixtures
  sh "${SCRIPT}" "${BATS_TEST_TMPDIR}/docker-entrypoint.sh" "${BATS_TEST_TMPDIR}/nginx.conf.j2"

  grep -qF '"$request_redacted" $status' "${BATS_TEST_TMPDIR}/nginx.conf.j2"
  grep -qF 'map $request $request_redacted {' "${BATS_TEST_TMPDIR}/nginx.conf.j2"
  grep -qF '"~*^(?<redact_pre>.*[?&]api-key=)[^&\s]*(?<redact_post>.*)$" "${redact_pre}REDACTED${redact_post}";' \
    "${BATS_TEST_TMPDIR}/nginx.conf.j2"
  assert_file_lacks_pattern '"[$]request"' "${BATS_TEST_TMPDIR}/nginx.conf.j2"
}

@test "an upstream file that no longer matches fails the build instead of passing unedited" {
  write_fixtures
  sed 's/^  alertad key --all$/  alertad key --all --text admin/' "${BATS_TEST_TMPDIR}/docker-entrypoint.sh" >"${BATS_TEST_TMPDIR}/changed.sh"
  repin "${BATS_TEST_TMPDIR}/changed.sh" "${BATS_TEST_TMPDIR}/nginx.conf.j2"

  run sh "${BATS_TEST_TMPDIR}/repinned.sh" "${BATS_TEST_TMPDIR}/changed.sh" "${BATS_TEST_TMPDIR}/nginx.conf.j2"
  [ "${status}" -ne 0 ]
  [[ "${output}" == *"'alertad key --all' not found"* ]]
}

@test "an upstream entrypoint that prints the environment again fails the build" {
  write_fixtures
  { cat "${BATS_TEST_TMPDIR}/docker-entrypoint.sh"; echo 'env | sort'; } >"${BATS_TEST_TMPDIR}/changed.sh"
  repin "${BATS_TEST_TMPDIR}/changed.sh" "${BATS_TEST_TMPDIR}/nginx.conf.j2"

  run sh "${BATS_TEST_TMPDIR}/repinned.sh" "${BATS_TEST_TMPDIR}/changed.sh" "${BATS_TEST_TMPDIR}/nginx.conf.j2"
  [ "${status}" -ne 0 ]
  [[ "${output}" == *"env dump found"* ]]
}

@test "unchanged upstream files pass the pins" {
  write_fixtures

  run sh "${SCRIPT}" "${BATS_TEST_TMPDIR}/docker-entrypoint.sh" "${BATS_TEST_TMPDIR}/nginx.conf.j2"
  [ "${status}" -eq 0 ]
}

@test "an entrypoint with an indented env dump fails on its pin" {
  write_fixtures
  mkdir "${BATS_TEST_TMPDIR}/changed"
  { cat "${BATS_TEST_TMPDIR}/docker-entrypoint.sh"; printf '%s\n' 'if [ -n "${DEBUG}" ]; then' '  env | sort' 'fi'; } \
    >"${BATS_TEST_TMPDIR}/changed/docker-entrypoint.sh"
  grep -qx '  env | sort' "${BATS_TEST_TMPDIR}/changed/docker-entrypoint.sh"

  run sh "${SCRIPT}" "${BATS_TEST_TMPDIR}/changed/docker-entrypoint.sh" "${BATS_TEST_TMPDIR}/nginx.conf.j2"
  [ "${status}" -ne 0 ]
  [[ "${output}" == *"upstream docker-entrypoint.sh changed, re-read it and update the pin"* ]]
}

@test "an nginx template with a line added fails on its pin" {
  write_fixtures
  mkdir "${BATS_TEST_TMPDIR}/changed"
  { cat "${BATS_TEST_TMPDIR}/nginx.conf.j2"; echo '# changed'; } >"${BATS_TEST_TMPDIR}/changed/nginx.conf.j2"

  run sh "${SCRIPT}" "${BATS_TEST_TMPDIR}/docker-entrypoint.sh" "${BATS_TEST_TMPDIR}/changed/nginx.conf.j2"
  [ "${status}" -ne 0 ]
  [[ "${output}" == *"upstream nginx.conf.j2 changed, re-read it and update the pin"* ]]
}
