# monitoring

## Alert rule selection

`templates/vm/vmalert.yaml` picks the rules each VMAlert evaluates.

A tenant VMAlert reads rules only from the namespaces labelled `namespace.cozystack.io/monitoring: <its namespace>`, which are the tenant's own namespace and any child tenant using its monitoring. Its vmselect holds metrics from those namespaces only, so a rule from anywhere else would be evaluated on series that are not there.

Platform monitoring, in `tenant-root` and `cozy-monitoring`, reads rules from every namespace except those labelled `monitoring.cozystack.io/scope: tenant`.

An application chart that ships alerts for its tenant renders them in its own namespace, scopes every expression to its own instance and sets `monitoring.cozystack.io/scope: tenant` on the rule object, as `packages/apps/postgres/templates/prometheus-rules.yaml` does. The tenant VMAlert picks those rules up, and the label keeps platform monitoring, which already evaluates the operator's cluster-wide copy, from evaluating them a second time.
