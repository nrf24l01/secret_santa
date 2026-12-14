package draw

import (
	"context"
	"crypto/rand"
	"fmt"
	"sort"
	"testing"
	"time"
)

func rng() *randWrapper {
	return &randWrapper{r: rand.Reader}
}

// randWrapper adapts crypto/rand to the Rander interface for tests.
type randWrapper struct{ r interface{} }

func (w *randWrapper) Perm(n int) ([]int, error) { return CryptoRand{}.Perm(n) }

func (w *randWrapper) Intn(n int) (int, error) {
	p, err := w.Perm(n)
	if err != nil || n == 0 {
		return 0, err
	}
	return p[0], nil
}

// fixedBudget is a deterministic solver budget for tests.
type fixedBudget struct {
	expansions int64
	deadline   time.Time
}

func (b *fixedBudget) Exhausted() bool {
	return b.expansions <= 0 || time.Now().After(b.deadline)
}

func (b *fixedBudget) Consume() bool {
	if b.Exhausted() {
		return false
	}
	b.expansions--
	return true
}

func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// TestFastPathProperties covers n=3..1000: exact set, uniqueness, no
// self/reciprocal pairs, single cycle.
func TestFastPathProperties(t *testing.T) {
	for n := 3; n <= 1000; n = nextN(n) {
		w := rng()
		cycle, err := FastPath(n, w)
		if err != nil {
			t.Fatalf("n=%d: %v", n, err)
		}
		if err := ValidateCycle(cycle); err != nil {
			t.Fatalf("n=%d invalid cycle: %v", n, err)
		}
	}
}

func nextN(n int) int {
	if n < 10 {
		return n + 1
	}
	if n < 100 {
		return n + 10
	}
	return n + 100
}

func TestFastPathTooFew(t *testing.T) {
	for n := 0; n <= 2; n++ {
		if _, err := FastPath(n, rng()); err == nil {
			t.Errorf("n=%d must fail", n)
		}
	}
}

// rulesFixture is the section 7.1 example:
// A's outgoing {B,C}, A's incoming {D,E}, B permits only D to give to B.
func rulesFixture() *Rules {
	n := 5 // A=0 B=1 C=2 D=3 E=4
	r := NewRules(n)
	r.SetOutgoing(0, map[int]bool{1: true, 2: true})
	r.SetIncoming(0, map[int]bool{3: true, 4: true})
	r.SetIncoming(1, map[int]bool{3: true})
	return r
}

func TestEdgeIntersection(t *testing.T) {
	r := rulesFixture()
	if r.EdgeAllowed(0, 1) {
		t.Error("A→B must be forbidden (B allows only D)")
	}
	if !r.EdgeAllowed(0, 2) {
		t.Error("A→C must be allowed")
	}
	if !r.EdgeAllowed(3, 0) {
		t.Error("D→A allowed: D is on A's incoming list")
	}
	if !r.EdgeAllowed(3, 1) {
		t.Error("D→B allowed")
	}
	if r.EdgeAllowed(1, 1) {
		t.Error("self edge forbidden")
	}
}

func TestUnrestrictedDefault(t *testing.T) {
	r := NewRules(4)
	if !r.EdgeAllowed(0, 1) || !r.EdgeAllowed(1, 0) {
		t.Error("default is unrestricted")
	}
	r.SetOutgoing(0, map[int]bool{})
	if r.EdgeAllowed(0, 1) || r.EdgeAllowed(0, 2) {
		t.Error("empty explicit allowlist permits nobody")
	}
	r.ClearOutgoing(0)
	if !r.EdgeAllowed(0, 1) {
		t.Error("clearing switches to unrestricted")
	}
}

func TestConstrainedSolverRespectsDirections(t *testing.T) {
	r := rulesFixture()
	s := NewSolver(context.Background(), r, rng(), &fixedBudget{expansions: 1000000, deadline: farFuture()})
	cycle, result, err := s.Solve(5)
	if err != nil {
		t.Fatal(err)
	}
	if result != ResultOK {
		t.Fatalf("result = %v", result)
	}
	if err := ValidateCycle(cycle); err != nil {
		t.Fatalf("invalid: %v", err)
	}
	for i := range cycle {
		from, to := cycle[i], cycle[(i+1)%len(cycle)]
		if !r.EdgeAllowed(from, to) {
			t.Fatalf("edge %d→%d violates rules; cycle %v", from, to, cycle)
		}
	}
	// The known feasible cycle is A→C→D→B→E→A.
	if fmt.Sprint(cycle) != fmt.Sprint([]int{0, 2, 3, 1, 4}) {
		t.Logf("cycle = %v (any legal cycle acceptable)", cycle)
	}
}

func TestZeroDegreeInfeasible(t *testing.T) {
	r := NewRules(4)
	r.SetOutgoing(0, map[int]bool{}) // nobody may receive from 0? no: 0 may give to nobody
	r.SetIncoming(1, map[int]bool{})
	s := NewSolver(context.Background(), r, rng(), &fixedBudget{expansions: 1000000, deadline: farFuture()})
	_, result, _ := s.Solve(4)
	if result != ResultInfeasible {
		t.Errorf("zero-degree must be proven infeasible, got %v", result)
	}
}

func TestSearchLimitDistinctFromInfeasible(t *testing.T) {
	// Tiny budget must yield SEARCH_LIMIT on a feasible graph, never INFEASIBLE.
	r := NewRules(6)
	s := NewSolver(context.Background(), r, rng(), &fixedBudget{expansions: 3, deadline: farFuture()})
	_, result, _ := s.Solve(6)
	if result != ResultSearchLimit {
		t.Errorf("result = %v, want SEARCH_LIMIT", result)
	}
}

func TestCancelledDistinct(t *testing.T) {
	r := NewRules(8)
	ctx := canceledContext()
	s := NewSolver(ctx, r, rng(), &fixedBudget{expansions: 1000000, deadline: farFuture()})
	_, result, _ := s.Solve(8)
	if result != ResultCancelled {
		t.Errorf("result = %v, want CANCELLED", result)
	}
}

// TestNoHamiltonianFixture: strongly connected, perfect matching exists,
// but no Hamiltonian cycle — proven INFEASIBLE (verified by enumeration).
func TestNoHamiltonianFixture(t *testing.T) {
	r := NewRules(6)
	fixtureEdges := [][2]int{{0, 1}, {0, 4}, {0, 5}, {1, 0}, {1, 2}, {1, 4}, {2, 1}, {3, 0}, {4, 2}, {4, 3}, {4, 5}, {5, 1}, {5, 3}, {5, 4}}
	for _, e := range fixtureEdges {
		r.AddEdge(e[0], e[1])
	}
	// Brute-force verification that the fixture truly has no Hamiltonian cycle.
	if bruteForceHamiltonian(6, fixtureEdges) {
		t.Fatal("fixture unexpectedly has a Hamiltonian cycle; test fixture is wrong")
	}
	s := NewSolver(context.Background(), r, rng(), &fixedBudget{expansions: 1000000, deadline: farFuture()})
	_, result, _ := s.Solve(6)
	if result != ResultInfeasible {
		t.Errorf("result = %v, want INFEASIBLE", result)
	}
}

func bruteForceHamiltonian(n int, edges [][2]int) bool {
	set := map[[2]int]bool{}
	for _, e := range edges {
		set[e] = true
	}
	perm := make([]int, n-1)
	for i := range perm {
		perm[i] = i + 1
	}
	ok := false
	var rec func(start int, cur []int, used []bool)
	rec = func(start int, cur []int, used []bool) {
		if ok {
			return
		}
		if len(cur) == n {
			last := cur[len(cur)-1]
			if set[[2]int{last, start}] {
				ok = true
			}
			return
		}
		for v := 1; v < n; v++ {
			if used[v] {
				continue
			}
			if set[[2]int{cur[len(cur)-1], v}] {
				used[v] = true
				rec(start, append(cur, v), used)
				used[v] = false
			}
		}
	}
	for start := 0; start < n && !ok; start++ {
		used := make([]bool, n)
		used[start] = true
		rec(start, []int{start}, used)
	}
	return ok
}

// TestFeasibilityMatchesExhaustive compares the solver against exhaustive
// enumeration for small random graphs.
func TestFeasibilityMatchesExhaustive(t *testing.T) {
	cases := buildRandomGraphs(40, 5)
	for i, edges := range cases {
		n := 5
		r := NewRules(n)
		for _, e := range edges {
			r.AddEdge(e[0], e[1])
		}
		// Every participant gets an explicit allowlist view so unlisted
		// vertices are fully constrained (empty lists forbid everything).
		outMap := make([]map[int]bool, n)
		inMap := make([]map[int]bool, n)
		for _, e := range edges {
			if outMap[e[0]] == nil {
				outMap[e[0]] = map[int]bool{}
			}
			if inMap[e[1]] == nil {
				inMap[e[1]] = map[int]bool{}
			}
			outMap[e[0]][e[1]] = true
			inMap[e[1]][e[0]] = true
		}
		for v := 0; v < n; v++ {
			r.SetOutgoing(v, outMap[v])
			r.SetIncoming(v, inMap[v])
		}
		ham := bruteForceHamiltonian(n, edges)
		s := NewSolver(context.Background(), r, rng(), &fixedBudget{expansions: 1000000, deadline: farFuture()})
		_, result, _ := s.Solve(n)
		got := result == ResultOK
		if got != ham {
			t.Errorf("case %d: solver=%v brute=%v edges=%v", i, result, ham, edges)
		}
	}
}

func buildRandomGraphs(count, n int) [][][2]int {
	var out [][][2]int
	w := rng()
	for c := 0; c < count; c++ {
		var edges [][2]int
		for a := 0; a < n; a++ {
			for b := 0; b < n; b++ {
				if a != b {
					v, _ := w.Intn(4)
					if v == 0 {
						edges = append(edges, [2]int{a, b})
					}
				}
			}
		}
		out = append(out, edges)
	}
	return out
}

func TestValidateRejectsIllegal(t *testing.T) {
	if err := ValidateCycle([]int{0, 1, 0, 2}); err == nil {
		t.Error("repeated vertex must be rejected")
	}
	if err := ValidateCycle([]int{0}); err == nil {
		t.Error("singleton must be rejected")
	}
	if err := ValidateCycle(nil); err == nil {
		t.Error("empty must be rejected")
	}
	c, _ := FastPath(5, rng())
	sort.Ints(c)
	for i := range c {
		if c[i] != i {
			t.Fatal("cycle must contain every vertex once")
		}
	}
}
