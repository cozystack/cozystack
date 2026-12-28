{{/*
  What both RabbitMQ strategies need to export and import definitions.
*/}}
{{- define "backupstrategy-controller.rabbitmqBrokerEnv" -}}
# The Cozystack RabbitMQ release name is prefixed with "rabbitmq-",
# so the operator's client Service and default-user Secret are
# rabbitmq-<app>. On restore .Release is the TARGET, so host and
# credentials point at the broker being restored into.
- name: RABBITMQ_HOST
  value: {{ printf "rabbitmq-{{ .Release.Name }}.{{ .Release.Namespace }}.svc" | quote }}
# optional: the cleanup run (on Backup deletion) only touches S3 and
# may execute after the source broker - and this Secret - are gone.
- name: RABBITMQ_USER
  valueFrom:
    secretKeyRef:
      name: {{ printf "rabbitmq-{{ .Release.Name }}-default-user" | quote }}
      key: username
      optional: true
- name: RABBITMQ_PASSWORD
  valueFrom:
    secretKeyRef:
      name: {{ printf "rabbitmq-{{ .Release.Name }}-default-user" | quote }}
      key: password
      optional: true
{{- end -}}

{{/* Shell functions over /tmp/definitions.json. */}}
{{- define "backupstrategy-controller.rabbitmqDefinitions" -}}
broker_api="http://${RABBITMQ_HOST}:15672/api"
broker() { curl -fsS --max-time 300 -u "${RABBITMQ_USER}:${RABBITMQ_PASSWORD}" "$@"; }

# The driver waits for the application to be Ready; the management API can
# still be warming up.
wait_for_broker() {
  for _ in $(seq 1 60); do
    if broker --max-time 5 "${broker_api}/overview" >/dev/null 2>&1; then return 0; fi
    sleep 5
  done
  echo "the management API of ${RABBITMQ_HOST} does not answer" >&2
  return 1
}

export_definitions() { broker "${broker_api}/definitions" -o /tmp/definitions.json; }

import_definitions() {
  echo "note: import is additive (POST /api/definitions merges); it does not delete objects created after the backup and does not change users"
  # Users, passwords and access to a vhost that exists belong to the
  # broker being restored into, so the backup does not change them. A
  # vhost the restore brings back gets its permissions back too, for
  # the users the broker has now.
  for kind in users vhosts; do
    broker "${broker_api}/${kind}?columns=name" -o "/tmp/${kind}.json"
  done
  jq --slurpfile users /tmp/users.json --slurpfile vhosts /tmp/vhosts.json '
    ($users[0] | map(.name)) as $users
    | ($vhosts[0] | map(.name)) as $vhosts
    | def restored: map(select(
        (.user | IN($users[])) and (.vhost | IN($vhosts[]) | not)));
    del(.users)
    | .permissions |= ((. // []) | restored)
    | .topic_permissions |= ((. // []) | restored)
  ' /tmp/definitions.json > /tmp/import.json
  broker -H "content-type: application/json" \
    -X POST "${broker_api}/definitions" --data-binary @/tmp/import.json
  echo "import complete"
}
{{- end -}}
