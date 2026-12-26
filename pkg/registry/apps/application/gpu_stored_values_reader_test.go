package application

import (
	"errors"
	"testing"
)

// gpuStoredValuesCorpus gathers the rows of the GPU parsing tables and the
// stored shapes a release can still carry.
func gpuStoredValuesCorpus() []string {
	corpus := []string{
		`{}`, `{"gpus":null}`, `{"gpus":[]}`,
		`{"gpus":[{"name":"nvidia.com/X","count":2}],"running":true}`,
		`{"gpus":[{"name":"nvidia.com/X","count":"x"}]}`,
		`{"gpus":[{"name":"nvidia.com/X","count":2},{"className":"a"}]}`,
		`{"gpus":[{"className":"a"}],"maxReplicas":0}`,
		`{"gpus":[{"name":"","className":"a"}]}`,
		`{"gpus":[{"name":"nvidia.com/X","className":""}]}`,
		`{"gpus":[{"className":"a","count":"invalid"}]}`,
	}
	for _, tc := range gpuSelectorCases {
		corpus = append(corpus, `{"gpus":`+tc.gpus+`}`)
	}
	for raw := range rawEntriesOnlyCases {
		corpus = append(corpus, raw)
	}
	for _, tc := range workerMaxReplicasCases {
		corpus = append(corpus, tc.values)
	}
	for _, tc := range gpuDemandSumCases {
		corpus = append(corpus, tc.raw)
	}
	for _, replicas := range machineIntegerReplicas {
		corpus = append(corpus, `{"gpus":[{"className":"a","count":1024}],"maxReplicas":`+replicas+`}`)
	}
	for _, tc := range workerReplicaPresenceCases {
		corpus = append(corpus, tc.raw)
	}
	for _, tc := range workerMinReplicasCases {
		corpus = append(corpus, tc.raw)
	}
	for _, tc := range gpuShortcutCases {
		if tc.kind != "Tenant" {
			corpus = append(corpus, tc.old, tc.next)
		}
	}
	for _, tc := range legacyEntryCases {
		corpus = append(corpus, tc.next)
	}
	for _, tc := range unreadableClassEntryCases {
		corpus = append(corpus, tc.old, tc.next)
	}
	for _, tc := range malformedSavedCases {
		corpus = append(corpus, tc.next)
	}
	return corpus
}

// Every reason the GPU readers give for values they cannot read names the
// field it sits in, so a refusal tells the writer what to change.
func TestGPUReadErrorsNameTheirField(t *testing.T) {
	for _, kind := range []string{vmInstanceKind, kubernetesNodesKind} {
		for _, raw := range gpuStoredValuesCorpus() {
			if _, err := gpuDemand(kind, []byte(raw)); err != nil {
				var fieldErr *gpuFieldError
				if !errors.As(err, &fieldErr) || fieldErr.path == nil || fieldErr.msg == "" {
					t.Errorf("%s %s: %v names no field", kind, raw, err)
				}
			}
		}
	}
	for _, tc := range malformedBudgetCases {
		raw := `{"resourceQuotas":{"` + tc.key + `":` + tc.value + `}}`
		var fieldErr *gpuFieldError
		if _, err := gpuDeclarationsWritten([]byte(raw), nil); !errors.As(err, &fieldErr) || fieldErr.path.String() != "spec.resourceQuotas["+tc.key+"]" {
			t.Errorf("%s: %v names no budget key", raw, err)
		}
	}
}
