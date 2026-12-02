"""Render each legacy pool case with helm unittest and print one digest per
case and mode: "legacy" renders the stored values, "classed" renders the pool
moved onto its migration class from classes.json. The class, renderer and defaults
annotations in top-level MachineDeployment metadata are left out of the
digest: the class-aware chart adds them outside every worker template. So are
the autoscaler's capacity label, taint and GPU hints, which the chart before
WorkerClass never rendered and the rollback proof skips too.

Usage: render.py CHART_DIR FIXTURES TEMP MODE[,MODE]"""
import copy
import hashlib
import json
import pathlib
import shutil
import subprocess
import sys

source, fixtures, temp = map(pathlib.Path, sys.argv[1:4])
modes = sys.argv[4].split(',')
chart = temp / 'chart'
shutil.copytree(source, chart, symlinks=False)
shutil.rmtree(chart / 'tests')
(chart / 'tests').mkdir()
classes = json.loads((fixtures / 'classes.json').read_text())
scheme = {
    'cluster.x-k8s.io/v1beta1/MachineSet': {'gvr': {'group': 'cluster.x-k8s.io', 'version': 'v1beta1', 'resource': 'machinesets'}, 'namespaced': True},
    'cluster.x-k8s.io/v1beta1/MachineDeployment': {'gvr': {'group': 'cluster.x-k8s.io', 'version': 'v1beta1', 'resource': 'machinedeployments'}, 'namespaced': True},
    'infrastructure.cluster.x-k8s.io/v1alpha1/KubevirtMachineTemplate': {'gvr': {'group': 'infrastructure.cluster.x-k8s.io', 'version': 'v1alpha1', 'resource': 'kubevirtmachinetemplates'}, 'namespaced': True},
    'infrastructure.cluster.x-k8s.io/v1alpha1/ProxmoxMachineTemplate': {'gvr': {'group': 'infrastructure.cluster.x-k8s.io', 'version': 'v1alpha1', 'resource': 'proxmoxmachinetemplates'}, 'namespaced': True},
    'cdi.kubevirt.io/v1beta1/DataVolume': {'gvr': {'group': 'cdi.kubevirt.io', 'version': 'v1beta1', 'resource': 'datavolumes'}, 'namespaced': True},
    'cozystack.io/v1alpha1/WorkerClass': {'gvr': {'group': 'cozystack.io', 'version': 'v1alpha1', 'resource': 'workerclasses'}, 'namespaced': False},
}
base_objects = [{'apiVersion': key.rsplit('/', 1)[0], 'kind': key.rsplit('/', 1)[1], 'metadata': {'name': 'scheme-only', 'namespace': 'scheme-only'}, 'spec': {}} for key in scheme]
base_objects.append({'apiVersion': 'cdi.kubevirt.io/v1beta1', 'kind': 'DataVolume', 'metadata': {'name': 'talos-worker-ce4c980550dd2ab1b17bbf2b08801c7eb59418eafe8f279833297925d67c7515-v1.13.12', 'namespace': 'cozy-public'}, 'spec': {'storage': {'storageClassName': 'replicated', 'resources': {'requests': {'storage': '6Gi'}}}}, 'status': {'phase': 'Succeeded'}})


def moved(values, migration):
    values = copy.deepcopy(values)
    for field in migration['remove'] or []:
        parent, _, member = field.partition('.')
        if member:
            values.get(parent, {}).pop(member, None)
        else:
            values.pop(parent, None)
    values['workerClassName'] = migration['name']
    # The migration writes the version and substrate a pool rendered from the
    # chart default, so a later default cannot move them under the class.
    defaults = json.loads((source / 'files/worker-defaults.json').read_text())
    values.setdefault('version', defaults['kubernetesVersion'])
    values.setdefault('substrate', 'kubevirt')
    return values


tests = []
for case in json.loads((fixtures / 'cases.json').read_text()):
    settings = {'cluster': 'k', 'version': 'v1.35', 'instanceType': '', 'resources': {'cpu': '2', 'memory': '4Gi'}, 'diskSize': '20Gi', 'storageClass': 'replicated', 'roles': ['ingress-nginx'], '_cluster': {'cluster-domain': 'cozy.local'}}
    settings.update(case['values'])
    for field in case.get('omit', []):
        settings.pop(field, None)
    migration = classes[case['name']]
    objects = base_objects + [{'apiVersion': 'cozystack.io/v1alpha1', 'kind': 'WorkerClass', 'metadata': {'name': migration['name']}, 'spec': migration['spec']}]
    for mode in modes:
        test = {'it': case['name'] + ' / ' + mode, 'set': settings if mode == 'legacy' else moved(settings, migration), 'kubernetesProvider': {'scheme': scheme, 'objects': objects}, 'asserts': [{'matchSnapshot': {}}]}
        if 'apiVersions' in case:
            test['capabilities'] = {'apiVersions': case['apiVersions']}
        tests.append(test)
suite = {'suite': 'legacy effective render corpus', 'templates': ['templates/nodegroup.yaml', 'templates/talos-reconcile-job.yaml', 'templates/image-factory-ca.yaml', 'templates/pre-delete-unpin.yaml'], 'release': {'name': 'kubernetes-nodes-k-md0', 'namespace': 'tenant-test'}, 'tests': tests}
(chart / 'tests/legacy_test.yaml').write_text(json.dumps(suite))
subprocess.run(['helm', 'unittest', '--update-snapshot', str(chart)], check=True, stdout=sys.stderr)
raw = subprocess.check_output(['yq', '--output-format=json', '.', str(chart / 'tests/__snapshot__/legacy_test.yaml.snap')])


def strip(node):
    """Snapshots hold documents as YAML text; ignore only the top-level
    MachineDeployment markers, never worker-template metadata."""
    if isinstance(node, dict):
        return {k: strip(v) for k, v in node.items()}
    if isinstance(node, str) and '\nkind: MachineDeployment\n' in '\n' + node:
        ignored = ('    workerclasses.cozystack.io/class:', '    workerclasses.cozystack.io/renderer:', '    workerclasses.cozystack.io/defaults:', '    capacity.cluster-autoscaler.kubernetes.io/labels:', '    capacity.cluster-autoscaler.kubernetes.io/taints:', '    capacity.cluster-autoscaler.kubernetes.io/gpu-type:', '    capacity.cluster-autoscaler.kubernetes.io/gpu-count:')
        return '\n'.join(line for line in node.split('\n') if not line.startswith(ignored))
    return node


# Only the MachineDeployment's top-level metadata markers are outside the
# worker template. A marker nested inside the template must stay in the proof.
_probe = 'kind: MachineDeployment\nmetadata:\n  annotations:\n    workerclasses.cozystack.io/class: c\nspec:\n  template:\n    metadata:\n      annotations:\n        workerclasses.cozystack.io/class: c\n'
assert strip(_probe).count('workerclasses.cozystack.io/class:') == 1
assert '        workerclasses.cozystack.io/class: c' in strip(_probe)
assert len(strip(_probe)) < len(_probe)
assert strip(_probe.replace('MachineDeployment', 'KubevirtMachineTemplate')) == _probe.replace('MachineDeployment', 'KubevirtMachineTemplate')
for _hint in ('capacity.cluster-autoscaler.kubernetes.io/labels', 'capacity.cluster-autoscaler.kubernetes.io/taints', 'capacity.cluster-autoscaler.kubernetes.io/gpu-type', 'capacity.cluster-autoscaler.kubernetes.io/gpu-count'):
    _hinted = _probe.replace('  annotations:\n', '  annotations:\n    ' + _hint + ': x\n', 1)
    assert strip(_hinted) == strip(_probe), _hint


digests = {}
for name, value in json.loads(raw).items():
    case, _, mode = name.rpartition(' / ')
    digests.setdefault(case, {})[mode] = hashlib.sha256(json.dumps(strip(value), sort_keys=True, separators=(',', ':')).encode()).hexdigest()
print(json.dumps(digests, indent=2, sort_keys=True))
