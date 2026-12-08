package quota

import "k8s.io/apimachinery/pkg/api/resource"

type edge struct {
	to, reverse int
	capacity    resource.Quantity
}

type circulation struct {
	graph   [][]edge
	balance []resource.Quantity
}

func newCirculation(vertices int) *circulation {
	return &circulation{graph: make([][]edge, vertices+2), balance: make([]resource.Quantity, vertices)}
}

func (f *circulation) connect(from, to int, capacity resource.Quantity) {
	forward := edge{to: to, reverse: len(f.graph[to]), capacity: capacity.DeepCopy()}
	backward := edge{to: from, reverse: len(f.graph[from])}
	f.graph[from] = append(f.graph[from], forward)
	f.graph[to] = append(f.graph[to], backward)
}

func (f *circulation) add(from, to int, lower, upper resource.Quantity) {
	capacity := upper.DeepCopy()
	capacity.Sub(lower)
	f.connect(from, to, capacity)
	f.balance[from].Sub(lower)
	f.balance[to].Add(lower)
}

func (f *circulation) feasible() bool {
	source, sink := len(f.balance), len(f.balance)+1
	required := resource.Quantity{}
	for vertex, balance := range f.balance {
		switch balance.Sign() {
		case 1:
			f.connect(source, vertex, balance)
			required.Add(balance)
		case -1:
			need := resource.Quantity{}
			need.Sub(balance)
			f.connect(vertex, sink, need)
		}
	}
	flow := f.maximum(source, sink, required)
	return flow.Cmp(required) == 0
}

// Dinic's blocking-flow phases depend on graph size, not budget magnitudes.
func (f *circulation) maximum(source, sink int, limit resource.Quantity) resource.Quantity {
	total := resource.Quantity{}
	level := make([]int, len(f.graph))
	for total.Cmp(limit) < 0 {
		for i := range level {
			level[i] = -1
		}
		level[source] = 0
		queue := []int{source}
		for head := 0; head < len(queue); head++ {
			from := queue[head]
			for _, edge := range f.graph[from] {
				if edge.capacity.Sign() > 0 && level[edge.to] < 0 {
					level[edge.to] = level[from] + 1
					queue = append(queue, edge.to)
				}
			}
		}
		if level[sink] < 0 {
			break
		}
		next := make([]int, len(f.graph))
		var push func(int, resource.Quantity) resource.Quantity
		push = func(from int, available resource.Quantity) resource.Quantity {
			if from == sink {
				return available
			}
			for next[from] < len(f.graph[from]) {
				i := next[from]
				edge := &f.graph[from][i]
				if edge.capacity.Sign() > 0 && level[edge.to] == level[from]+1 {
					amount := available.DeepCopy()
					if edge.capacity.Cmp(amount) < 0 {
						amount = edge.capacity.DeepCopy()
					}
					sent := push(edge.to, amount)
					if sent.Sign() > 0 {
						edge.capacity.Sub(sent)
						f.graph[edge.to][edge.reverse].capacity.Add(sent)
						return sent
					}
				}
				next[from]++
			}
			return resource.Quantity{}
		}
		for total.Cmp(limit) < 0 {
			remaining := limit.DeepCopy()
			remaining.Sub(total)
			sent := push(source, remaining)
			if sent.Sign() == 0 {
				break
			}
			total.Add(sent)
		}
	}
	return total
}
