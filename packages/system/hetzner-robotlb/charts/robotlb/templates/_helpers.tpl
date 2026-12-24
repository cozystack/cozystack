{{- define "robotlb.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Object name prefix, cut to 63 characters for the DNS label limit; a release
name that already contains the chart name is used alone.
*/}}
{{- define "robotlb.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{- define "robotlb.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "robotlb.labels" -}}
helm.sh/chart: {{ include "robotlb.chart" . | quote }}
{{ include "robotlb.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service | quote }}
{{- end }}

{{- define "robotlb.selectorLabels" -}}
app.kubernetes.io/name: {{ include "robotlb.name" . | quote }}
app.kubernetes.io/instance: {{ .Release.Name | quote }}
{{- end }}

{{- define "robotlb.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "robotlb.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{- define "robotlb.leaseRoleName" -}}
{{- printf "%s-leader-election" (include "robotlb.fullname" .) }}
{{- end }}

{{/*
An envs value as an environment variable string. Numbers from a values file
arrive as float64, which prints as 3.1536e+07; JSON prints it as 31536000.
A value left empty in a values file arrives as nil.
*/}}
{{- define "robotlb.envValue" -}}
{{- if kindIs "invalid" . }}
{{- else if kindIs "string" . }}
{{- . }}
{{- else }}
{{- toJson . }}
{{- end }}
{{- end }}

{{/*
"true" when leader election is on, empty otherwise. It reads a null
leaderElection as off, so no template stops on a nil pointer before
robotlb.validate refuses it with a message.
*/}}
{{- define "robotlb.leaderElect" -}}
{{- if dig "enabled" false (.Values.leaderElection | default dict) }}true{{ end }}
{{- end }}

{{- define "robotlb.validate" -}}
{{- if not (kindIs "map" .Values.leaderElection) }}
{{- fail "leaderElection must be a map such as {enabled: false}" }}
{{- end }}
{{- $owned := dict
  "ROBOTLB_METRICS_BIND_ADDRESS" "metrics.port"
  "ROBOTLB_HEALTH_PROBE_BIND_ADDRESS" "probes.port"
  "ROBOTLB_LEADER_ELECT" "leaderElection.enabled"
  "ROBOTLB_LEADER_ELECTION_NAMESPACE" "leaderElection.enabled"
  "ROBOTLB_LEADER_ELECTION_ID" "the release fullname"
}}
{{- range $name, $value := $owned }}
{{- if hasKey ($.Values.envs | default dict) $name }}
{{- fail (printf "envs.%s is set by the chart from %s" $name $value) }}
{{- end }}
{{- end }}
{{- if and (gt (int .Values.replicas) 1) (not (include "robotlb.leaderElect" .)) }}
{{- fail "replicas above 1 run several controllers on the same balancers; set leaderElection.enabled" }}
{{- end }}
{{- if eq (int .Values.metrics.port) (int .Values.probes.port) }}
{{- fail "metrics.port and probes.port must differ" }}
{{- end }}
{{- end }}
