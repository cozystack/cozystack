{{- /*
mongodb_exporter sidecar, added to every pod the operator runs: each replica
set member (rs0, or every shard), each config server and each mongos router.

Each exporter reads only the mongod or mongos in its own pod over localhost,
so the target needs no Service name or cluster domain and follows the topology
as replicas, shards and routers are added. The connection is plaintext, which
the chart's preferTLS mode accepts.

It logs in as the operator's built-in clusterMonitor user (clusterMonitor,
read on local, and the operator's explainRole), the least privileged system
user that can run getDiagnosticData and replSetGetStatus. The operator creates
that user on the config servers and on every shard, as its own PMM integration
relies on, so the same credentials work on every pod. They come from the users
Secret the CR names (spec.secrets.users), which exists before the pods do; the
operator's internal copy only appears once it has reconciled.

--compatible-mode adds the mongodb_mongod_* and mongodb_mongos_* names the
dashboards in dashboards/mongodb query. Those names are derived from
getDiagnosticData, so that collector has to stay on.
*/ -}}
{{- define "mongodb.metrics.sidecars" -}}
- name: metrics-exporter
  image: {{ include "cozy-lib.image" (list "percona/mongodb_exporter:0.54.0@sha256:934e9db87e85e0fa63654e73c3504845993a254e898783ca905e65a68848b5a4" $) }}
  args:
    - --mongodb.uri=mongodb://127.0.0.1:27017/admin
    - --mongodb.direct-connect
    - --mongodb.global-conn-pool
    - --compatible-mode
    - --collector.diagnosticdata
    - --collector.replicasetstatus
    - --web.listen-address=:9216
  env:
    - name: MONGODB_USER
      valueFrom:
        secretKeyRef:
          name: {{ $.Release.Name }}-percona-server-mongodb-users
          key: MONGODB_CLUSTER_MONITOR_USER
    - name: MONGODB_PASSWORD
      valueFrom:
        secretKeyRef:
          name: {{ $.Release.Name }}-percona-server-mongodb-users
          key: MONGODB_CLUSTER_MONITOR_PASSWORD
  ports:
    - name: metrics
      containerPort: 9216
      protocol: TCP
  resources:
    requests:
      cpu: 20m
      memory: 32Mi
    limits:
      memory: 128Mi
  securityContext:
    allowPrivilegeEscalation: false
    capabilities:
      drop:
        - ALL
    readOnlyRootFilesystem: true
    runAsNonRoot: true
{{- end -}}
