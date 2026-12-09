# monitoring

## Alert rule selection

`templates/vm/vmalert.yaml` picks the rules each VMAlert evaluates.

A tenant VMAlert reads rules only from the namespaces labelled `namespace.cozystack.io/monitoring: <its namespace>`, which are the tenant's own namespace and any child tenant using its monitoring. Its vmselect holds metrics from those namespaces only, so a rule from anywhere else would be evaluated on series that are not there.

Platform monitoring, in `tenant-root` and `cozy-monitoring`, reads rules from every namespace and skips the rule objects labelled `monitoring.cozystack.io/scope: tenant`.

The label goes on a rule object only when platform monitoring already evaluates every rule in it cluster-wide. An application chart whose operator ships such a copy renders the tenant copy in its own namespace, scopes every expression to its own instance and sets `monitoring.cozystack.io/scope: tenant` on the rule object, as `packages/apps/postgres/templates/prometheus-rules.yaml` does. The tenant VMAlert picks those rules up, and the label keeps platform monitoring from evaluating them a second time.

A rule object with any rule that has no cluster-wide copy stays unlabelled, or platform monitoring stops evaluating that rule. `packages/system/seaweedfs/templates/alerts.yaml` has no platform copy at all. `packages/extra/etcd/templates/prometheus-rules.yaml` overlaps with `packages/system/monitoring-agents/alerts/etcd.yaml`, but its peer round-trip and HTTP rules exist only in the tenant chart, so it stays unlabelled too.
