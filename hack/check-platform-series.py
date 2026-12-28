#!/usr/bin/env python3
"""Fail when a rule reads a metric family that platformSeries does not keep.

tenant-root keeps only platformSeries (packages/system/monitoring-agents/
values.yaml) of the tenant namespaces, so an alert or recording rule on any
other family goes silent for tenants without an error. Every family read by a
rule in packages/ must match platformSeries, be the output of a recording rule,
or be listed in NO_TENANT_SERIES or, with its job, in MANAGEMENT_JOB below. The
rules only a tenant's own VMAlert evaluates are not read.

Usage: python3 hack/check-platform-series.py
"""

from pathlib import Path
import re
import subprocess
import sys

VALUES = "packages/system/monitoring-agents/values.yaml"

# Families whose series never carry a tenant namespace, neither in namespace nor
# in exported_namespace, so tenant-root keeps them without platformSeries. Check
# the exporter's label set before adding one: a rule that does not group by
# namespace says nothing about the labels of the series it reads.
NO_TENANT_SERIES = [
    "ALERTS",  # written by vmalert, not by vmagent
    "address_controller_ipaddresses",  # class, phase
    "drbd_.*",
    "goldpinger_.*",
    "keda_build_info",
    "kubelet_(certificate_manager|pleg|pod_worker|server_expiration)_.*",
    "kubelet_node_name",
    "kubernetes_build_info",
    "linstor_.*",
    "metallb_.*",
    "node_.*",
    "ovn_.*",
    "vmagent_remotewrite_pending_data_bytes",  # the rule reads the platform's vmagent
]

# The label of a rule that only the VMAlert of a tenant evaluates, over the
# tenant's own store.
TENANT_SCOPE = r"^    monitoring\.cozystack\.io/scope: tenant$"

# Families that carry a tenant's namespace too, since the platform vmagent also
# scrapes the control planes of tenant clusters, under a job of their own. A
# rule reads only the management cluster's when each selector names this job.
# Every pattern ends with ".*".
MANAGEMENT_JOB = {
    "aggregator_unavailable_apiservice.*": "kube-apiserver",
    "apiserver_.*": "kube-apiserver",
    "rest_client_requests_total.*": "kube-apiserver",
    "scheduler_.*": "kube-scheduler",
}

# Families with a tenant's namespace that something other than a rule reads from
# tenant-root. Their queries are not in this repository or not in a rule file,
# so they are listed here by hand.
OTHER_READERS = {
    "OpenCost 1.120 (its own exporter's series, read back)": [
        "container_cpu_allocation",
        "container_gpu_allocation",
        "container_memory_allocation_bytes",
        "deployment_match_labels",
        "kubecost_load_balancer_cost",
        "pod_pvc_allocation",
        "service_selector_labels",
        "statefulSet_match_labels",
    ],
    "vertical-pod-autoscaler history": [
        "container_cpu_usage_seconds_total",
        "container_memory_working_set_bytes",
        "kube_pod_labels",
    ],
    "WorkloadMonitor controller": [
        "SeaweedFS_s3_bucket_physical_size_bytes",
        "SeaweedFS_s3_bucket_size_bytes",
    ],
    "Postgres autoscaling (packages/apps/postgres/templates/_autoscaling.tpl)": [
        "cnpg_backends_total",
        "cnpg_collector_wal_records",
        "cnpg_pg_replication_lag",
        "container_cpu_usage_seconds_total",
        "kube_pod_labels",
    ],
    "tenants counting the nodes of their clusters (kube-state-metrics values)": [
        "capi_machine_info",
        "capi_machine_status_condition",
        "capi_machine_status_phase",
    ],
    "flux/flux-stats dashboard": [
        "gotk_resource_info",
    ],
}

KEYWORDS = {"and", "bool", "default", "group_left", "group_right", "if", "ifnot",
            "inf", "keep_metric_names", "limit", "nan", "offset", "or", "unless"}
STRING = r'"(?:\\.|[^"\\])*"|\'(?:\\.|[^\'\\])*\''


def families(expr):
    """The metric names an expression reads."""
    expr = re.sub(r"\{\{.*?\}\}", " ", expr, flags=re.S)
    # A selector by __name__ names its families in the value; for a pattern
    # such as "foo_.*" a sample name stands in for all of them.
    names = {re.sub(r"\.[*+]", "x", value)
             for value in re.findall(r'__name__\s*=~?\s*"([^"]+)"', expr)}
    expr = re.sub(STRING, " ", expr)
    expr = re.sub(r"#.*", " ", expr)
    expr = re.sub(r"\{[^{}]*\}", " ", expr)
    expr = re.sub(r"\[[^\[\]]*\]", " ", expr)
    expr = re.sub(r"\b(by|without|on|ignoring|group_left|group_right)\s*\([^()]*\)",
                  " ", expr, flags=re.I)
    for match in re.finditer(r"(?<![\w:])[A-Za-z_:][\w:]*", expr):
        if (match.group().lower() not in KEYWORDS
                and not expr[match.end():].lstrip().startswith("(")):
            names.add(match.group())
    return names


def management_only(expr):
    """The names of MANAGEMENT_JOB families that every selector in the
    expression reads with the job of the management cluster."""
    expr = re.sub(r"\{\{.*?\}\}", " ", expr, flags=re.S)
    for job in MANAGEMENT_JOB.values():
        expr = re.sub(rf"""\bjob\s*=\s*(["']){job}\1""", f"@{job}@", expr)
    expr = re.sub(STRING, " ", expr)
    expr = re.sub(r"#.*", " ", expr)
    scoped, unscoped = set(), set()
    for family, job in MANAGEMENT_JOB.items():
        for match in re.finditer(rf"(?<![\w:])({family[:-2]}[\w:]*)\s*(\{{[^{{}}]*\}})?", expr):
            (scoped if f"@{job}@" in (match[2] or "") else unscoped).add(match[1])
    return scoped - unscoped


def rules(text):
    """Yield (key, value) for each record and expr in a rule file.

    Rule files are read as text, since many of them are Helm templates and
    some render only with a value turned on.
    """
    lines = text.split("\n")
    for number, line in enumerate(lines):
        match = re.match(r"(\s*(?:- )?)(record|expr):\s*(.*)$", line)
        if not match:
            continue
        indent, key, value = len(match[1]), match[2], match[3]
        if key == "record":
            yield key, value.strip(" \"'")
            continue
        block = []
        for following in lines[number + 1:]:
            if following.strip() and len(following) - len(following.lstrip()) <= indent:
                break
            block.append(following)
        if re.match(r"[|>][-+0-9]*\s*(#.*)?$", value):
            value = ""
        elif value[:1] in ("'", '"'):
            quote = value[0]
            value = "\n".join([value, *block]).strip()
            block = []
            value = value[1:].rsplit(quote, 1)[0]
            value = value.replace('\\"', '"') if quote == '"' else value.replace("''", "'")
        yield key, "\n".join([value, *block])


def platform_series():
    block = re.search(r"^platformSeries:\n((?:  .*\n)+)", Path(VALUES).read_text(), re.M)
    if not block:
        sys.exit(f"{VALUES} has no platformSeries list")
    return [line.strip()[2:].strip(" \"'") for line in block[1].splitlines()
            if line.strip().startswith("- ")]


def tenant_only(text):
    """Whether every rule of the file is skipped by the VMAlert of target."""
    kinds = len(re.findall(r"^kind: (?:PrometheusRule|VMRule)$", text, re.M))
    return kinds > 0 and kinds == len(re.findall(TENANT_SCOPE, text, re.M))


def main():
    files = subprocess.run(
        ["git", "grep", "-lE", r"^[[:space:]]*(- )?(alert|record):[[:space:]]", "--",
         "packages/**.yaml", "packages/**.yml", "packages/**.tpl",
         ":!packages/**/tests/**", ":!packages/**/crds/**"],
        capture_output=True, text=True).stdout.split()
    if not files:
        sys.exit("no rule files found under packages/")

    recorded, read, tenants = set(), {}, set()
    for file in files:
        text = Path(file).read_text()
        if tenant_only(text):
            continue
        for key, value in rules(text):
            if key == "record":
                recorded.add(value)
                continue
            names = families(value)
            tenants |= names - management_only(value)
            for name in names:
                read.setdefault(name, set()).add(file)

    kept = platform_series()
    known = re.compile("|".join(f"(?:{p})" for p in kept + NO_TENANT_SERIES))
    management = re.compile("|".join(f"(?:{p})" for p in MANAGEMENT_JOB))
    missing = {name: sorted(files) for name, files in read.items()
               if name not in recorded and not known.fullmatch(name)
               and (name in tenants or not management.fullmatch(name))}
    kept_only = re.compile("|".join(f"(?:{p})" for p in kept))
    for reader, names in OTHER_READERS.items():
        for name in names:
            if not kept_only.fullmatch(name):
                missing.setdefault(name, []).append(reader)

    for name in sorted(missing):
        print(f"{name}: read by {', '.join(missing[name])}")
    if missing:
        sys.exit(f"\ntenant-root drops these families of tenant namespaces. Add them to "
                 f"platformSeries in {VALUES}, or to NO_TENANT_SERIES in {sys.argv[0]} when "
                 "the exporter never labels them with a tenant's namespace. A rule on "
                 "apiserver_* or scheduler_* of the management cluster needs "
                 "job=\"kube-apiserver\" or job=\"kube-scheduler\" in every selector.")
    print(f"{len(read)} families in {len(files)} rule files are kept")


if __name__ == "__main__":
    main()
