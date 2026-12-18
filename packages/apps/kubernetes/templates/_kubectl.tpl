{{- define "kubernetes.tenantKubectlImage" -}}
{{- $path := printf "images/kubectl-%s.tag" .Values.version -}}
{{- $image := .Files.Get $path | trim -}}
{{- if eq $image "" -}}
{{- fail (printf "No tenant kubectl image for Kubernetes %s: %s is missing or empty" .Values.version $path) -}}
{{- end -}}
{{- include "cozy-lib.image" (list $image .) -}}
{{- end -}}

{{- /* A Job that calls both the management and the tenant API keeps its own
       kubectl for the management cluster and runs the tenant calls through
       /tenant-bin/kubectl, which this init container copies from the image
       matching the tenant minor. The calling Job declares the tenant-bin
       emptyDir and mounts it into the container that makes those calls. */}}
{{- define "kubernetes.tenantKubectlInitContainer" -}}
- name: tenant-kubectl
  image: {{ include "kubernetes.tenantKubectlImage" . | quote }}
  imagePullPolicy: IfNotPresent
  command: [/bin/sh, -ec, 'cp /usr/bin/kubectl /tenant-bin/kubectl']
  securityContext:
    allowPrivilegeEscalation: false
    readOnlyRootFilesystem: true
    capabilities:
      drop: ["ALL"]
  resources:
    requests:
      cpu: 10m
      memory: 64Mi
    limits:
      cpu: 100m
      memory: 128Mi
  volumeMounts:
    - name: tenant-bin
      mountPath: /tenant-bin
{{- end -}}
