#!/usr/bin/env bats
# -----------------------------------------------------------------------------
# packages/apps/kubernetes-nodes checks every value it reads from a WorkerClass
# against files/workerclass-shapes.json, so that a class stored without its
# provider policy fails the render with the class and the field named instead
# of reaching a template that cannot read it. The first test fails when a
# template reads a class field the table does not list; the second gives every
# field of the table a value of the wrong type, every list element and map value
# a null, and every object whose keys the table closes an unknown one, and
# requires the render to name it.
#
# Run with: bats hack/kubernetes-nodes-class-shapes_test.bats
# -----------------------------------------------------------------------------

load test_helper

CHART=packages/apps/kubernetes-nodes
SHAPES=$CHART/files/workerclass-shapes.json

# Every field of the table, one JSON object per line: path (a jq path under the
# WorkerClass), field (as the chart names it), type, whether an object refuses
# keys the table does not list, whether it is a list element or map value,
# where null is refused too, substrate, and the bootstrap provider of the class
# the field belongs to.
shape_fields() {
    jq -c '
      def fields($shape; $path; $field; $element):
        [{path: $path, field: $field, type: $shape.type, closed: ($shape.closed // false), element: $element}]
        + (if $shape.type == "object" then
             [($shape.fields // {}) | to_entries[] | .key as $k
               | fields(.value; $path + [$k]; (if $field == "" then $k else $field + "." + $k end); false)[]]
             + (if $shape.values then fields($shape.values; $path + ["k"]; $field + "[\"k\"]"; true) else [] end)
           elif $shape.type == "list" then fields($shape.items; $path + [0]; $field + "[0]"; true)
           else [] end);
      [ (fields(.spec; ["spec"]; ""; false)[] | . + {substrate: "kubevirt", provider: "talos"}),
        (.bootstrapConfig | to_entries[] | .key as $p
          | fields(.value; ["spec", "bootstrapConfig"]; "bootstrapConfig"; false)[] | . + {substrate: "kubevirt", provider: $p}),
        (.infrastructureConfig | to_entries[] | .key as $s
          | fields(.value; ["spec", "infrastructureConfig"]; "infrastructureConfig"; false)[] | . + {substrate: $s, provider: "talos"}) ]
      | map(select(.field != "")) | unique_by([.field, .substrate])[]' "$SHAPES"
}

# The class fields the chart's templates read, one per line, in the table's
# notation. A class reaches the templates as the spec workerContext reads, the
# Talos settings it copies into .Values.talos, and the image source, module
# list and template tags it copies into .Values.
read_fields() {
    local files=("$CHART"/templates/*.tpl "$CHART"/templates/*.yaml)
    {
        grep -ohE '\$spec\.[A-Za-z]+' "${files[@]}" | sed 's/^\$spec\.//'
        grep -ohE '\$config\.[A-Za-z]+|(index|hasKey|get) \$config "[A-Za-z]+"' "${files[@]}" \
            | sed -E 's/^\$config\.//; s/^.* "([A-Za-z]+)"$/\1/; s/^/bootstrapConfig./'
        grep -ohE '(Values\.talos|\$talos|[ (]\.talos)\.[A-Za-z]+' "${files[@]}" \
            | sed -E 's/^.*talos\.([A-Za-z]+)$/bootstrapConfig.\1/'
        grep -ohE '\$infrastructureConfig\.[A-Za-z]+' "${files[@]}" | sed 's/^\$infrastructureConfig\./infrastructureConfig./'
        grep -ohE '(\.osImage|\$img)\.[A-Za-z]+|(hasKey|index|get) \$img "[A-Za-z]+"' "${files[@]}" \
            | sed -E 's/^.*\.([A-Za-z]+)$/\1/; s/^.* "([A-Za-z]+)"$/\1/; s/^/infrastructureConfig.osImage./'
        grep -ohE '\$builtin\.[A-Za-z]+' "${files[@]}" | sed 's/^\$builtin\./infrastructureConfig.osImage.builtin./'
        grep -ohE '\$factory\.[A-Za-z]+|pick \(\.Values\.osImage\.factory[^)]*\)( "[A-Za-z]+")+' "${files[@]}" \
            | grep -oE '\.[A-Za-z]+$|"[A-Za-z]+"' | tr -d '."' | sed 's/^/infrastructureConfig.osImage.factory./'
        sed -n '/define "kubernetes-nodes.kernelModules"/,/^{{- end -}}$/p' "$CHART/templates/_helpers.tpl" \
            | grep -ohE '\.(name|parameters)\b' | sed 's/^\./bootstrapConfig.kernelModules[0]./'
        grep -ohE 'pick \(\. \| default dict\)( "[A-Za-z]+")+' "${files[@]}" \
            | grep -oE '"[A-Za-z]+"' | tr -d '"' | sed 's/^/bootstrapConfig.kernelModules[0]./'
        grep -ohE '(\.proxmox|\$proxmox)\.templateTags' "${files[@]}" | sed 's/^.*/infrastructureConfig.templateTags/'
    } | sort -u
}

@test "every class field a template reads is in the shape table" {
    known=$(shape_fields | jq -r .field | sort -u)
    reads=$(read_fields)
    [ -n "$reads" ]
    missing=$(comm -13 <(printf '%s\n' "$known") <(printf '%s\n' "$reads"))
    if [ -n "$missing" ]; then
        printf 'read by the chart, missing from %s:\n%s\n' "$SHAPES" "$missing" >&2
        return 1
    fi
}

@test "a value of the wrong type at any field of the shape table, a null element or map value, or an unknown key where the table lists every key, fails the render with the class and the field named" {
    copy="$BATS_TEST_TMPDIR/chart"
    cp -RL "$CHART" "$copy"
    shape_fields | jq -s '
      def base($s; $p):
        if $p == "kairos" then
          {bootstrapProvider: "kairos", bootstrapConfig: {imageRepository: "registry.example.com/kairos"}, infrastructureProvider: $s}
        else
          {bootstrapProvider: "talos",
           bootstrapConfig: {version: "v1.13.12", schematicID: "abc123",
                             imageFactoryURL: "https://factory.example.com",
                             installerRepository: "registry.example.com/installer"},
           infrastructureProvider: $s}
          + (if $s == "proxmox" then {infrastructureConfig: {templateTags: ["talos-v1.13.12"]}} else {} end)
        end;
      def article: . as $t | {string: "a string", bool: "a boolean", object: "an object", list: "a list"}[$t];
      [.[] | . + {value: (if .type == "string" then true else "x" end), message: "is not \(.type | article)"},
             (select(.element) | . + {value: null, message: "is not \(.type | article)"}),
             (select(.closed) | . + {path: (.path + ["unknown"]), value: "x", message: "is not a field of \(.field)", field: "\(.field).unknown"})]
      | to_entries | map(.key as $i | .value + {name: "c\($i)"}) as $cases
      | {suite: "a WorkerClass value of the wrong type",
         templates: ["templates/nodegroup.yaml"],
         release: {name: "kubernetes-nodes-myk8s-md0", namespace: "tenant-test"},
         capabilities: {apiVersions: ["cozystack.io/v1alpha1/WorkerClass"]},
         set: {cluster: "myk8s", _cluster: {"cluster-domain": "cozy.local"}, instanceType: "",
               resources: {cpu: "2", memory: "4Gi"}},
         kubernetesProvider: {
           scheme: {"cozystack.io/v1alpha1/WorkerClass": {gvr: {group: "cozystack.io", version: "v1alpha1", resource: "workerclasses"}, namespaced: false}},
           objects: [$cases[] | {apiVersion: "cozystack.io/v1alpha1", kind: "WorkerClass", metadata: {name: .name},
                                 spec: (. as $c | {spec: base($c.substrate; $c.provider)} | setpath($c.path; $c.value) | .spec)}]},
         tests: [$cases[] | {
           it: "names \(.field) set to \(.value | tojson) in a \(.provider) \(.substrate) class",
           set: {workerClassName: .name, substrate: .substrate},
           asserts: [{failedTemplate: {errorPattern:
             ("WorkerClass \"\(.name)\": \(.field) \(.message)" | gsub("(?<c>[][.()*+?^$|{}\\\\])"; "\\\(.c)"))}}]}]}' \
        > "$copy/tests/class_shapes_test.yaml"
    run helm unittest --file tests/class_shapes_test.yaml "$copy"
    [ "$status" -eq 0 ] || { echo "$output" >&2; return 1; }
}
