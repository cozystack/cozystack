"""Render each legacy pool case with helm unittest and print one digest per
case and mode. "legacy" renders the values the pool stores. "classed" renders
the pool moved onto the WorkerClass the legacy render recorded in its
class-spec annotation, the way the migration moves it: the four OS keys
removed and workerClassName set, nothing else. A digest leaves out only the
workerclasses.cozystack.io/ annotations of the MachineDeployment itself, which
sit outside every worker template.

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


def settings(case):
    values = {'cluster': 'k', 'version': 'v1.35', 'instanceType': '', 'resources': {'cpu': '2', 'memory': '4Gi'}, 'diskSize': '20Gi', 'storageClass': 'replicated', 'roles': ['ingress-nginx'], '_cluster': {'cluster-domain': 'cozy.local'}}
    values.update(case['values'])
    for field in case.get('omit', []):
        values.pop(field, None)
    return values


def moved(values, name):
    values = copy.deepcopy(values)
    for field in ('talos', 'kernelModules', 'osImage'):
        values.pop(field, None)
    values.get('proxmox', {}).pop('templateTags', None)
    values['workerClassName'] = name
    return values


def render(tests, name):
    chart = temp / name
    shutil.copytree(source, chart, symlinks=False)
    shutil.rmtree(chart / 'tests')
    (chart / 'tests').mkdir()
    suite = {'suite': 'legacy render corpus', 'templates': ['templates/nodegroup.yaml', 'templates/talos-reconcile-job.yaml', 'templates/image-factory-ca.yaml', 'templates/pre-delete-unpin.yaml'], 'release': {'name': 'kubernetes-nodes-k-md0', 'namespace': 'tenant-test'}, 'tests': tests}
    (chart / 'tests/corpus_test.yaml').write_text(json.dumps(suite))
    subprocess.run(['helm', 'unittest', '--update-snapshot', str(chart)], check=True, stdout=sys.stderr)
    raw = subprocess.check_output(['yq', '--output-format=json', '.', str(chart / 'tests/__snapshot__/corpus_test.yaml.snap')])
    return json.loads(raw)


def documents(snapshot):
    """Snapshots hold each rendered document as YAML text."""
    for value in snapshot.values():
        for text in (value if isinstance(value, list) else [value]):
            yield text


def recorded_spec(snapshot):
    for text in documents(snapshot):
        doc = json.loads(subprocess.check_output(['yq', '--output-format=json', '.'], input=text.encode()))
        if doc.get('kind') == 'MachineDeployment':
            return json.loads(doc['metadata']['annotations']['workerclasses.cozystack.io/class-spec'])
    raise SystemExit('no MachineDeployment in the legacy render')


def strip(node):
    if isinstance(node, dict):
        return {k: strip(v) for k, v in node.items()}
    if isinstance(node, list):
        return [strip(v) for v in node]
    if isinstance(node, str) and '\nkind: MachineDeployment\n' in '\n' + node:
        out, annotations = [], False
        for line in node.split('\n'):
            if line == '  annotations:':
                annotations = True
            elif not line.startswith('    '):
                annotations = False
            if annotations and line.startswith('    workerclasses.cozystack.io/'):
                continue
            out.append(line)
        return '\n'.join(out)
    return node


# Only the MachineDeployment's own annotations are outside the worker
# templates; an annotation nested inside its template stays in the digest.
_probe = 'kind: MachineDeployment\nmetadata:\n  annotations:\n    workerclasses.cozystack.io/class: c\nspec:\n  template:\n    metadata:\n      annotations:\n        workerclasses.cozystack.io/class: c\n'
assert strip(_probe).count('workerclasses.cozystack.io/class:') == 1
assert '        workerclasses.cozystack.io/class: c' in strip(_probe)


def digest(value):
    return hashlib.sha256(json.dumps(strip(value), sort_keys=True, separators=(',', ':')).encode()).hexdigest()


cases = json.loads((fixtures / 'cases.json').read_text())
out = {case['name']: {} for case in cases}
capabilities = {'apiVersions': ['cozystack.io/v1alpha1/WorkerClass']}
tests = []
for case in cases:
    test = {'it': case['name'], 'set': settings(case), 'kubernetesProvider': {'scheme': scheme, 'objects': base_objects}, 'asserts': [{'matchSnapshot': {}}]}
    if 'apiVersions' in case:
        test['capabilities'] = {'apiVersions': case['apiVersions']}
    tests.append(test)
legacy = render(tests, 'legacy')
for case in cases:
    out[case['name']]['legacy'] = digest(legacy[case['name']])
if 'classed' in modes:
    tests = []
    for case in cases:
        name = 'legacy-' + hashlib.sha256(case['name'].encode()).hexdigest()[:40]
        workerclass = {'apiVersion': 'cozystack.io/v1alpha1', 'kind': 'WorkerClass', 'metadata': {'name': name}, 'spec': recorded_spec(legacy[case['name']])}
        test = {'it': case['name'], 'set': moved(settings(case), name), 'kubernetesProvider': {'scheme': scheme, 'objects': base_objects + [workerclass]}, 'capabilities': {'apiVersions': case.get('apiVersions', []) + capabilities['apiVersions']}, 'asserts': [{'matchSnapshot': {}}]}
        tests.append(test)
    classed = render(tests, 'classed')
    for case in cases:
        out[case['name']]['classed'] = digest(classed[case['name']])
if 'legacy' not in modes:
    for value in out.values():
        value.pop('legacy')
print(json.dumps(out, indent=2, sort_keys=True))
