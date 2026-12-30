# shellcheck shell=bash
set -euo pipefail
# BIN is the Kafka CLI directory; the Strimzi image ships it at /opt/kafka/bin.
# Overridable only so hack/kafka-backup-script.bats can point it at stubbed
# kafka-topics.sh / kafka-configs.sh; the Job never sets it.
BIN="${BIN:-/opt/kafka/bin}"
TAB=$(printf '\t')
# Kafka 4 rejects a smaller topic segment.bytes; Kafka 3.x accepted down to 14.
SEGMENT_BYTES_MIN=1048576
KAFKA_INTEGER=$'^[\001- ]*([+-]?)0*([0-9]+)[\001- ]*$'
# Overridable for the same reason as BIN: hack/kafka-backup-script.bats points it
# at a per-test path so runs cannot read back a previous test's records. The Job
# never sets it.
file="${METADATA_FILE:-/tmp/kafka-metadata.txt}"
# The directory the private-CA bundle is mounted at. Overridable for the same
# reason as BIN: the bats test points the CA probe at a stub dir; the Job mounts
# endpointCASecretName at /etc/s3-ca and never sets this.
CA_DIR="${S3_CA_DIR:-/etc/s3-ca}"

# Validate MODE up front and fail closed on anything unexpected. internal/
# template renders the input unchanged when it fails, so a broken env render
# would ship the literal "{{ .Mode }}"; without this guard the bare `else`
# below would run the destructive restore path under the guise of a backup.
case "${MODE}" in
  backup|restore|cleanup) ;;
  *) echo "unknown MODE '${MODE}' (expected backup|restore|cleanup)" >&2; exit 1 ;;
esac

case "${S3_ENDPOINT}" in
  http://*|https://*) base="${S3_ENDPOINT}" ;;
  *) base="https://${S3_ENDPOINT}" ;;
esac
# ARTIFACT_URI is s3://<bucket>/<key>. Split it, then build the HTTP
# object URL honouring path-style vs virtual-hosted addressing.
case "${ARTIFACT_URI}" in
  s3://*) rest="${ARTIFACT_URI#s3://}"; bucket="${rest%%/*}"; key="${rest#*/}" ;;
  *) echo "expected an s3:// artifact URI, got '${ARTIFACT_URI}' (set spec.artifactURITemplate)" >&2; exit 1 ;;
esac
# Split the endpoint into scheme, host, optional port and optional path
# prefix. IPv6-safe: a bracketed literal ([::1]) keeps its brackets and only
# a colon OUTSIDE them is the port separator.
scheme="${base%%://*}"
rest2="${base#*://}"
hostport="${rest2%%/*}"
case "${rest2}" in */*) pathpart="/${rest2#*/}" ;; *) pathpart="" ;; esac
case "${hostport}" in
  \[*\]*) host="${hostport%%\]*}]"; after="${hostport##*\]}"; port="${after#:}"; [ "${port}" = "${after}" ] && port="" ;;
  *) host="${hostport%%:*}"; port="${hostport##*:}"; [ "${port}" = "${hostport}" ] && port="" ;;
esac
if [ "${scheme}" = http ]; then defport=80; else defport=443; fi
if [ "${S3_FORCE_PATH_STYLE}" = "false" ]; then
  reqhost="${bucket}.${host}"
  objpath="${pathpart}/${key}"
else
  reqhost="${host}"
  objpath="${pathpart}/${bucket}/${key}"
fi
# The Host header curl sends, which is what gets signed: curl leaves the port
# out exactly when it is the scheme's default.
authority="${reqhost}"
if [ -n "${port}" ] && [ "${port}" != "${defport}" ]; then authority="${reqhost}:${port}"; fi

# S3 canonical URI: every byte but the unreserved ones and "/" percent-encoded,
# once. The masked value keeps bash 3.2 from sign-extending a byte above 0x7f.
uri_path() {
  local LC_ALL=C s=$1 out='' c i
  for ((i = 0; i < ${#s}; i++)); do
    c=${s:i:1}
    case "${c}" in
      [A-Za-z0-9._~/-]) out+=${c} ;;
      *) printf -v c '%d' "'${c}"; printf -v c '%%%02X' "$((c & 255))"; out+=${c} ;;
    esac
  done
  printf '%s' "${out}"
}
objpath=$(uri_path "${objpath}")
obj_url="${scheme}://${authority}${objpath}"

EMPTY_SHA256=e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855
hmac() { printf '%s' "$2" | openssl dgst -sha256 -mac HMAC -macopt "$1" -r | cut -d' ' -f1; }
# s3 METHOD PAYLOAD_SHA256 [curl args...] sends one SigV4-signed request for
# the object. The signature is computed here, not by curl --aws-sigv4, because
# the curl in the Strimzi image cannot sign for S3: 7.76.1-40.el9 (Strimzi
# 1.2) signs the Host without a non-default port while sending it with one,
# and 7.76.1-43.el9 (Strimzi 1.3.1) carries a RHEL backport of the S3 payload
# handling that lists x-amz-content-sha256 in SignedHeaders without ever
# sending the header. Either way the backend answers every request with 403.
#
# TLS verification is on by default against the image CA store; a private-CA
# endpoint is honoured via the optional /etc/s3-ca mount (endpointCASecretName),
# and -k only on explicit insecureSkipTLSVerify opt-in, never as a fallback.
TLS=()
case "${scheme}" in
  https)
    if [ -f "${CA_DIR}/ca.crt" ]; then TLS=(--cacert "${CA_DIR}/ca.crt");
    elif [ -f "${CA_DIR}/tls.crt" ]; then TLS=(--cacert "${CA_DIR}/tls.crt");
    elif [ "${S3_INSECURE_SKIP_VERIFY:-false}" = "true" ]; then TLS=(-k);
    fi
    ;;
esac
s3() {
  local method=$1 payload=$2 now day scope creq sts k sig
  shift 2
  now=$(date -u +%Y%m%dT%H%M%SZ)
  day=${now%%T*}
  scope="${day}/${S3_REGION}/s3/aws4_request"
  creq=$(printf '%s\n%s\n\nhost:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\n\nhost;x-amz-content-sha256;x-amz-date\n%s' \
    "${method}" "${objpath}" "${authority}" "${payload}" "${now}" "${payload}")
  sts=$(printf 'AWS4-HMAC-SHA256\n%s\n%s\n%s' "${now}" "${scope}" "$(printf '%s' "${creq}" | sha256sum | cut -d' ' -f1)")
  k=$(hmac "key:AWS4${AWS_SECRET_ACCESS_KEY}" "${day}")
  k=$(hmac "hexkey:${k}" "${S3_REGION}")
  k=$(hmac "hexkey:${k}" s3)
  k=$(hmac "hexkey:${k}" aws4_request)
  sig=$(hmac "hexkey:${k}" "${sts}")
  # --path-as-is: curl would otherwise resolve dot segments in a key and send
  # a path other than the one signed.
  curl --path-as-is ${TLS[@]+"${TLS[@]}"} -X "${method}" \
    -H "x-amz-date: ${now}" \
    -H "x-amz-content-sha256: ${payload}" \
    -H "Authorization: AWS4-HMAC-SHA256 Credential=${AWS_ACCESS_KEY_ID}/${scope}, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=${sig}" \
    "$@" "${obj_url}"
}

# Cleanup runs when the owning Backup is deleted: delete the object and exit
# before any broker access (the source may already be gone). A missing object
# is success (delete is idempotent), so a non-2xx/404 exits non-zero and the
# controller retries rather than orphaning the object.
if [ "${MODE}" = cleanup ]; then
  echo "deleting ${ARTIFACT_URI}"
  code=$(s3 DELETE "${EMPTY_SHA256}" -sS -o /dev/null -w '%{http_code}' || true)
  case "${code}" in
    2*|404) echo "deleted (HTTP ${code})"; exit 0 ;;
    *) echo "delete failed: HTTP ${code}" >&2; exit 1 ;;
  esac
fi

# A cluster with requireAuthentication lets no anonymous client in. Its chart
# then creates a user for this Job, whose login line arrives here; without one
# the cluster takes the Job as it is.
CLIENT=()
if [ -n "${KAFKA_JAAS_CONFIG:-}" ]; then
  client_file=$(mktemp)
  printf 'security.protocol=SASL_PLAINTEXT\nsasl.mechanism=SCRAM-SHA-512\nsasl.jaas.config=%s\n' \
    "${KAFKA_JAAS_CONFIG}" > "${client_file}"
  CLIENT=(--command-config "${client_file}")
fi
# kafka topics|configs [args...] runs that CLI against the cluster.
kafka() {
  local tool=$1
  shift
  "${BIN}/kafka-${tool}.sh" --bootstrap-server "${BOOTSTRAP}" ${CLIENT[@]+"${CLIENT[@]}"} "$@"
}

# Extract PartitionCount / ReplicationFactor from a --describe summary line;
# empty output means an unparsable describe.
describe_field() { printf '%s' "$1" | grep -oE "$2: [0-9]+" | awk '{print $2}'; }

if [ "${MODE}" = backup ]; then
  echo "exporting Kafka topic metadata from ${BOOTSTRAP}"
  # Fail closed: a failed --list must abort, not read as "no topics" and upload
  # an empty backup that reports success. An empty list after a SUCCESSFUL call
  # is a legitimate "no user topics" state.
  if ! all=$(kafka topics --list --exclude-internal); then
    echo "cannot list topics on ${BOOTSTRAP}" >&2; exit 1
  fi
  : > "${file}"
  # Topic names cannot contain whitespace, so word-splitting is safe and keeps
  # the loop in the current shell (a piped while would swallow exits into a
  # subshell).
  for t in ${all}; do
    [ -n "${t}" ] || continue
    # kafka-topics --topic is a Java REGEX filter, not a literal name:
    # "audit.events" would also match "audit-events". Wrap the name in \Q...\E
    # so it matches exactly the one topic (a missing topic still yields exit 1 /
    # empty, preserved).
    if ! desc=$(kafka topics --describe --topic "\Q${t}\E"); then
      echo "cannot describe topic ${t}" >&2; exit 1
    fi
    line=${desc%%$'\n'*}
    parts=$(describe_field "${line}" PartitionCount)
    rf=$(describe_field "${line}" ReplicationFactor)
    { [ -n "${parts}" ] && [ -n "${rf}" ]; } || { echo "unparsable describe for ${t}: ${line}" >&2; exit 1; }
    printf 'T%s%s%s%s%s%s\n' "${TAB}" "${t}" "${TAB}" "${parts}" "${TAB}" "${rf}" >> "${file}"
    # Non-default configs, ONE per line from kafka-configs --describe
    # ("  key=value sensitive=... synonyms=..."), so a value that contains a
    # comma stays in its own tab-separated field — the comma-joined "Configs:"
    # summary cannot be split unambiguously.
    if ! cfgout=$(kafka configs --describe --entity-type topics --entity-name "${t}"); then
      echo "cannot describe configs for ${t}" >&2; exit 1
    fi
    # Fail closed like the --list guard: grep exit 1 is "no non-default configs"
    # (fine); any other exit is an I/O error and must abort, not silently drop
    # the topic's configs.
    if cfglines=$(printf '%s\n' "${cfgout}" | grep -E '^[[:space:]]+[^[:space:]=]+='); then :; else
      rc=$?; [ "${rc}" -eq 1 ] || { echo "cannot parse configs for ${t}" >&2; exit 1; }
      cfglines=""
    fi
    if [ -n "${cfglines}" ]; then
      printf '%s\n' "${cfglines}" | while read -r cl; do
        kv=${cl%% sensitive=*}
        k=${kv%%=*}
        v=${kv#*=}
        printf 'C%s%s%s%s%s%s\n' "${TAB}" "${t}" "${TAB}" "${k}" "${TAB}" "${v}" >> "${file}"
      done
    fi
    echo "  ${t}: partitions=${parts} rf=${rf}"
  done
  s3 PUT "$(sha256sum < "${file}" | cut -d' ' -f1)" -fsS --upload-file "${file}"
  echo "uploaded ${ARTIFACT_URI}"
else
  echo "restoring Kafka topic metadata into ${BOOTSTRAP} from ${ARTIFACT_URI}"
  s3 GET "${EMPTY_SHA256}" -fsS -o "${file}"
  # Probe existence with --list, fail closed: a --describe under 2>/dev/null
  # cannot tell "topic absent" from "broker unreachable" (Kafka 3.9.1 exits 1
  # for both, and the distinguishing text goes to stdout). --list instead fails
  # the whole restore when the broker is unreachable, so a transient outage is
  # never misread as "absent" and routed into --create.
  if ! live=$(kafka topics --list); then
    echo "cannot list topics on ${BOOTSTRAP}" >&2; exit 1
  fi
  # Redirect (not a pipe) so an exit inside aborts the whole script.
  while IFS="${TAB}" read -r kind a b c; do
    case "${kind}" in
    T)
      t=$a; parts=$b; rf=$c
      # Validate the RECORDED shape (from the stored object) before it reaches the
      # numeric comparisons below or --create: a non-numeric parts makes
      # `[ "${lp}" -lt "${parts}" ]` exit 2, and an `if` condition is exempt from
      # errexit, so the topic would be skipped yet reported restored. A
      # well-formed but wrong-content object (which curl -f cannot catch) must
      # fail loudly, like the unrecognised-record-kind guard below.
      case "${parts}" in ''|*[!0-9]*) echo "unparsable recorded partition count for ${t}: '${parts}'" >&2; exit 1 ;; esac
      case "${rf}" in ''|*[!0-9]*) echo "unparsable recorded replication factor for ${t}: '${rf}'" >&2; exit 1 ;; esac
      # grep -F -x: literal whole-line match against the live list. Here-string,
      # not a pipe: `grep -q` exits at the first match, and a pipe would SIGPIPE
      # the producer once the topic's line is far enough from the end of a large
      # list, which pipefail turns into a false "not found" that misroutes an
      # existing topic into --create.
      if grep -qxF -- "${t}" <<<"${live}"; then
        if ! desc=$(kafka topics --describe --topic "\Q${t}\E"); then
          echo "cannot describe existing topic ${t}" >&2; exit 1
        fi
        line=${desc%%$'\n'*}
        lp=$(describe_field "${line}" PartitionCount)
        lrf=$(describe_field "${line}" ReplicationFactor)
        # Validate the live shape parsed (as the backup path does for parts/rf):
        # an empty lp/lrf makes the numeric comparisons below exit 2, which the
        # if/elif would swallow and report the topic restored without altering.
        { [ -n "${lp}" ] && [ -n "${lrf}" ]; } || { echo "unparsable live describe for ${t}: ${line}" >&2; exit 1; }
        # A restore that cannot reach the recorded shape must fail loudly, not
        # report success against a divergent topic.
        if [ "${lrf}" != "${rf}" ]; then
          echo "topic ${t}: replication factor differs (live=${lrf} backup=${rf}); cannot reconcile" >&2; exit 1
        fi
        if [ "${lp}" -lt "${parts}" ]; then
          kafka topics --alter --topic "\Q${t}\E" --partitions "${parts}"
        elif [ "${lp}" -gt "${parts}" ]; then
          echo "topic ${t}: live has ${lp} partitions, backup ${parts}; Kafka cannot decrease partitions" >&2; exit 1
        fi
      else
        kafka topics --create --topic "${t}" --partitions "${parts}" --replication-factor "${rf}"
      fi
      echo "  topic ${t}: partitions=${parts} rf=${rf}"
      ;;
    C)
      t=$a; k=$b; v=$c
      # A backup taken on Kafka 3.x can carry topic configs Kafka 4.2/4.3
      # reject, which would stop the restore halfway. The same limits are in
      # packages/apps/kafka/templates/topics.yaml,
      # packages/core/platform/templates/_helpers.tpl and
      # packages/core/platform/images/migrations/migrations/61.
      case "${k}" in
        message.downconversion.enable|message.format.version|message.timestamp.difference.max.ms)
          echo "    config ${t}: skipping ${k}, removed in Kafka 4" >&2
          continue
          ;;
        segment.bytes)
          # Kafka trims characters up to U+0020 and reads the rest with
          # Integer.parseInt, which allows a sign and leading zeros.
          if [[ "${v}" =~ ${KAFKA_INTEGER} ]] && [ "${BASH_REMATCH[1]#+}${BASH_REMATCH[2]}" -lt "${SEGMENT_BYTES_MIN}" ]; then
            echo "    config ${t}: raising segment.bytes from ${BASH_REMATCH[1]#+}${BASH_REMATCH[2]} to ${SEGMENT_BYTES_MIN}, the Kafka 4 minimum" >&2
            v=${SEGMENT_BYTES_MIN}
          fi
          ;;
      esac
      # Bracket-group only when the value contains a comma, so kafka-configs
      # does not split it into bogus key=val tokens.
      case "${v}" in
        *,*) add="${k}=[${v}]" ;;
        *)   add="${k}=${v}" ;;
      esac
      kafka configs --alter --entity-type topics --entity-name "${t}" --add-config "${add}"
      echo "    config ${t}: ${k}"
      ;;
    *)
      # Fail closed on an unrecognised record: a well-formed but wrong-content
      # object (curl -f catches transport errors, not a wrong-content 200) must
      # not restore a subset of topics and still report success.
      echo "unrecognised metadata record kind '${kind}' (corrupt or wrong object?)" >&2; exit 1
      ;;
    esac
  done < "${file}"
  echo "restore complete"
fi
